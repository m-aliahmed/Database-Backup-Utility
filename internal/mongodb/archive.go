package mongodb

import (
	"bufio"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// An archive starts with this number, then BSON documents describing what it
// holds, then a terminator.
const (
	archiveMagic = 0x8199e26d
	terminator   = 0xffffffff
	maxDocument  = 16 << 20
)

// contents is what a backup archive holds.
type contents struct {
	database    string
	collections []string
	// special is set when restoring needs more than rights on the database:
	// stored JavaScript, time series or validation rules.
	special bool
}

// readArchive reads the description at the start of a gzipped mongodump
// archive, then the rest of the file, so that a truncated or damaged file is
// found before it is used.
func readArchive(path string) (contents, error) {
	var found contents
	f, err := os.Open(path)
	if err != nil {
		return found, err
	}
	defer f.Close()

	damaged := func(err error) (contents, error) {
		return found, fmt.Errorf("%s is not a complete mongodump archive: %w", path, err)
	}
	unzipped, err := gzip.NewReader(bufio.NewReader(f))
	if err != nil {
		return damaged(err)
	}
	var word [4]byte
	if _, err := io.ReadFull(unzipped, word[:]); err != nil || binary.LittleEndian.Uint32(word[:]) != archiveMagic {
		return damaged(errors.New("wrong file type"))
	}

	// The first document describes the dump itself and has no collection.
	for {
		if _, err := io.ReadFull(unzipped, word[:]); err != nil {
			return damaged(err)
		}
		size := binary.LittleEndian.Uint32(word[:])
		if size == terminator {
			break
		}
		if size < 5 || size > maxDocument {
			return damaged(errors.New("bad document size"))
		}
		doc := make([]byte, size)
		copy(doc, word[:])
		if _, err := io.ReadFull(unzipped, doc[4:]); err != nil {
			return damaged(err)
		}
		var entry struct {
			Database   string `bson:"db"`
			Collection string `bson:"collection"`
			Metadata   string `bson:"metadata"`
		}
		if err := bson.Unmarshal(doc, &entry); err != nil {
			return damaged(err)
		}
		if entry.Collection == "" {
			continue
		}
		if found.database != "" && found.database != entry.Database {
			return found, fmt.Errorf("%s holds more than one database", path)
		}
		found.database = entry.Database
		found.collections = append(found.collections, entry.Collection)
		if needsRestoreRole(entry.Collection, entry.Metadata) {
			found.special = true
		}
	}

	// Reading to the end checks the gzip length and checksum.
	if _, err := io.Copy(io.Discard, unzipped); err != nil {
		return damaged(err)
	}
	if len(found.collections) == 0 {
		return found, fmt.Errorf("%s holds no collections", path)
	}
	return found, nil
}

func needsRestoreRole(collection, metadata string) bool {
	if collection == "system.js" || strings.HasPrefix(collection, "system.buckets.") {
		return true
	}
	var m struct {
		Type    string `json:"type"`
		Options struct {
			Validator map[string]any `json:"validator"`
		} `json:"options"`
	}
	if err := json.Unmarshal([]byte(metadata), &m); err != nil {
		return false
	}
	return m.Type == "timeseries" || len(m.Options.Validator) > 0
}

func (c contents) has(collection string) bool {
	return slices.Contains(c.collections, collection)
}
