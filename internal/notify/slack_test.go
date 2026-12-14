package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSlack(t *testing.T) {
	var got string
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = string(body)
		w.WriteHeader(status)
		io.WriteString(w, "no_service")
	}))
	defer server.Close()
	webhook := server.URL + "/services/SECRET"

	// A cancelled context, as after Ctrl-C, still sends.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Slack(ctx, webhook, "a <b> & c"); err != nil {
		t.Fatal(err)
	}
	var sent struct{ Text string }
	if err := json.Unmarshal([]byte(got), &sent); err != nil {
		t.Fatal(err)
	}
	if want := "a \x26lt;b\x26gt; \x26amp; c"; sent.Text != want {
		t.Errorf("sent %q, want %q", sent.Text, want)
	}

	status = http.StatusNotFound
	for _, address := range []string{webhook, "http://127.0.0.1:1/services/SECRET", "SECRET", "http://[SECRET"} {
		err := Slack(context.Background(), address, "x")
		if err == nil {
			t.Errorf("%s: no error", address)
		} else if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("the error shows the address: %v", err)
		}
	}
}
