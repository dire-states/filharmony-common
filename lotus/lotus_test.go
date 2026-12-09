package lotus

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/filecoin-project/go-address"
)

func serve(t *testing.T, status int, body string) *Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "tok")
}

// Whether an error means "the node refused, nothing happened" (*RPCError) or
// "outcome unknown" decides whether a push may be retried.
func TestErrorClassification(t *testing.T) {
	for name, c := range map[string]struct {
		status  int
		body    string
		refused bool
		text    string
	}{
		"rpc error":         {200, `{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"not enough funds"}}`, true, "not enough funds"},
		"rpc error on 500":  {500, `{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"boom"}}`, true, "boom"},
		"bad token":         {401, ``, true, "check the API token"},
		"forbidden, text":   {403, `missing permission`, true, "missing permission"},
		"bad gateway":       {502, `<html>bad gateway</html>`, false, "unexpected response"},
		"empty 200":         {200, ``, false, "unexpected response"},
		"no result, no err": {200, `{"jsonrpc":"2.0","id":1}`, false, "unexpected response"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := serve(t, c.status, c.body).StateNetworkName(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.text) {
				t.Fatalf("%v", err)
			}
			if _, refused := errors.AsType[*RPCError](err); refused != c.refused {
				t.Fatalf("refused = %v: %v", refused, err)
			}
		})
	}
	// A dead node is unknown too.
	c := serve(t, 200, ``)
	c.url = "http://127.0.0.1:1"
	if _, err := c.StateNetworkName(context.Background()); err == nil {
		t.Fatal("no error")
	} else if _, refused := errors.AsType[*RPCError](err); refused {
		t.Fatalf("a dead node counted as a refusal: %v", err)
	}
}

func TestResults(t *testing.T) {
	name, err := serve(t, 200, `{"jsonrpc":"2.0","id":1,"result":"dragonfly"}`).StateNetworkName(context.Background())
	if err != nil || name != "dragonfly" {
		t.Fatalf("%q %v", name, err)
	}
	// null is a result: "not found" for the lookups.
	c := serve(t, 200, `{"jsonrpc":"2.0","id":1,"result":null}`)
	if pci, err := c.StateSectorPreCommitInfo(context.Background(), address.Undef, 1); err != nil || pci != nil {
		t.Fatalf("%+v %v", pci, err)
	}
}

func TestOversizedResponse(t *testing.T) {
	old := maxResponseSize
	maxResponseSize = 64
	defer func() { maxResponseSize = old }()
	big := `{"jsonrpc":"2.0","id":1,"result":"` + strings.Repeat("x", 100) + `"}`
	_, err := serve(t, 200, big).StateNetworkName(context.Background())
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("%v", err)
	}
}
