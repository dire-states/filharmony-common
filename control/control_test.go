package control

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const token = "s3cret-token"

type echoIn struct {
	Say string `json:"say" jsonschema:"what to say"`
}

func newTestServer() *Server {
	s := NewServer("wdpost", "host1", "0.1.0", token)
	s.Health = func(context.Context) ([]string, any) { return nil, map[string]bool{"enabled": true} }
	Add(s, "echo", "Echo", "Says it back.", Read, func(_ context.Context, in echoIn) (any, error) {
		if in.Say == "" {
			return nil, errors.New("nothing to say")
		}
		return map[string]string{"said": in.Say}, nil
	})
	return s
}

func TestAuth(t *testing.T) {
	srv := httptest.NewServer(newTestServer().Handler())
	defer srv.Close()
	for _, auth := range []string{"", "Bearer wrong", "Bearer " + token + "x", token} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/status", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("auth %q: %s", auth, resp.Status)
		}
		if strings.Contains(string(body), token) {
			t.Fatal("token echoed")
		}
	}
	if s := NewServer("x", "", "", ""); true {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
		req.Header.Set("Authorization", "Bearer ")
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatal("empty server token accepted a request")
		}
	}
}

func TestClientServer(t *testing.T) {
	for _, transport := range []string{"tcp", "unix"} {
		t.Run(transport, func(t *testing.T) {
			addr := "127.0.0.1:0"
			if transport == "unix" {
				addr = "unix://" + filepath.Join(t.TempDir(), "c.sock")
			}
			l, err := Listen(addr)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() { _ = newTestServer().Serve(ctx, l) }()
			url := "http://" + l.Addr().String()
			if transport == "unix" {
				url = addr
			}
			c := NewClient("wdpost", url, token)

			st, err := c.Status(ctx)
			if err != nil || !st.Healthy || st.Component != "wdpost" || st.Protocol != 1 {
				t.Fatalf("status: %+v %v", st, err)
			}
			ts, err := c.Tools(ctx)
			if err != nil || len(ts) != 1 || ts[0].Kind != Read || ts[0].InputSchema.Properties["say"] == nil {
				t.Fatalf("tools: %+v %v", ts, err)
			}
			out, err := c.Call(ctx, "echo", echoIn{Say: "hi"})
			if err != nil || string(out) != `{"said":"hi"}` {
				t.Fatalf("call: %s %v", out, err)
			}
			if out, err = c.Call(ctx, "echo", RawArgs(`{"say":"raw"}`)); err != nil || string(out) != `{"said":"raw"}` {
				t.Fatalf("raw call: %s %v", out, err)
			}
			_, err = c.Call(ctx, "echo", nil)
			if te, ok := errors.AsType[*ToolError](err); !ok || te.Message != "nothing to say" || te.Code != http.StatusUnprocessableEntity {
				t.Fatalf("tool error: %v", err)
			}
			_, err = c.Call(ctx, "nope", nil)
			if te, ok := errors.AsType[*ToolError](err); !ok || te.Code != http.StatusNotFound {
				t.Fatalf("unknown tool: %v", err)
			}
			_, err = NewClient("wdpost", url, "wrong").Status(ctx)
			if te, ok := errors.AsType[*ToolError](err); !ok || te.Code != http.StatusUnauthorized {
				t.Fatalf("wrong token: %v", err)
			}
		})
	}
}

func TestUnreachable(t *testing.T) {
	ctx := context.Background()
	for _, url := range []string{"http://127.0.0.1:1", "unix://" + filepath.Join(t.TempDir(), "none.sock")} {
		_, err := NewClient("winpost", url, token).Status(ctx)
		if !IsUnreachable(err) {
			t.Fatalf("%s: %v", url, err)
		}
		if !strings.Contains(err.Error(), "winpost is unreachable") {
			t.Fatal(err)
		}
	}
}

func TestInProcessCall(t *testing.T) {
	s := newTestServer()
	out, err := s.Call(context.Background(), "echo", json.RawMessage(`{"say":"x"}`))
	if err != nil || out.(map[string]string)["said"] != "x" {
		t.Fatalf("%v %v", out, err)
	}
}

func TestUnknownArgumentRefused(t *testing.T) {
	s := newTestServer()
	if _, err := s.Call(context.Background(), "echo", json.RawMessage(`{"say":"x","sya":"y"}`)); err == nil || !strings.Contains(err.Error(), "sya") {
		t.Fatalf("a misspelled argument was accepted: %v", err)
	}
}

func TestHungDaemonIsUnreachable(t *testing.T) {
	// It accepts the connection and never answers.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	old := metaTimeout
	metaTimeout = 200 * time.Millisecond
	defer func() { metaTimeout = old }()
	c := NewClient("sealer", "http://"+l.Addr().String(), token)
	start := time.Now()
	if _, err := c.Status(context.Background()); !IsUnreachable(err) {
		t.Fatalf("status: %v", err)
	}
	if _, err := c.Tools(context.Background()); !IsUnreachable(err) {
		t.Fatalf("tools: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the hung daemon held the client up")
	}
}
