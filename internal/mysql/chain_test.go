package mysql

import (
	"strings"
	"testing"
)

// What mysqlbinlog writes: a statement run with another default database, a
// statement with none, one with the database as default, and row changes.
const binlogText = `# at 4
#241215  9:00:00 server id 1  end_log_pos 126 CRC32 0x00000000 	Start: binlog ver: 4
BINLOG '
c2hvcCBzaG9wIHNob3A=
'/*!*/;
# at 200
#241215  9:00:01 server id 1  end_log_pos 300 CRC32 0x00000000 	Query	thread_id=8	exec_time=0	error_code=0
SET TIMESTAMP=1/*!*/;
create table shop.u(x int)
/*!*/;
# at 300
#241215  9:00:02 server id 1  end_log_pos 400 CRC32 0x00000000 	Query	thread_id=8	exec_time=0	error_code=0
use ` + "`shop`" + `/*!*/;
create table w(x int)
/*!*/;
# at 400
#241215  9:00:03 server id 1  end_log_pos 500 CRC32 0x00000000 	Query	thread_id=8	exec_time=0	error_code=0
use ` + "`other`" + `/*!*/;
create table shopping(x int)
/*!*/;
# at 500
BINLOG '
IHNob3AgaW4gYmFzZTY0
'/*!*/;
# at 4
BINLOG 'x'/*!*/;
# at 90
drop table SHOP.t
/*!*/;
`

func TestMentionScanner(t *testing.T) {
	s := newMentionScanner("shop")
	// Write in pieces that split lines.
	for text := binlogText; text != ""; {
		n := min(len(text), 17)
		if _, err := s.Write([]byte(text[:n])); err != nil {
			t.Fatal(err)
		}
		text = text[n:]
	}
	s.flush()

	want := map[eventKey]bool{{0, "200"}: true, {0, "300"}: true, {1, "90"}: true}
	if len(s.found) != len(want) {
		t.Errorf("found %v, want %v", s.found, want)
	}
	for key := range want {
		if !s.found[key] {
			t.Errorf("missed %v in %v", key, s.found)
		}
	}
	if got := (eventKey{1, "90"}).describe([]string{"binlog.000001", "binlog.000002"}); !strings.Contains(got, "binlog.000002") {
		t.Errorf("describe: %q", got)
	}
}

func TestParseMeta(t *testing.T) {
	m, err := parseMeta([]byte(`{"database":"shop","server_uuid":"u","start":{"file":"b.1","pos":4},"end":{"file":"b.2","pos":9}}`))
	if err != nil || m.End != (Position{"b.2", 9}) {
		t.Errorf("%+v %v", m, err)
	}
	if _, err := parseMeta([]byte(`{"database":"shop"}`)); err == nil {
		t.Error("an incomplete meta was accepted")
	}
}
