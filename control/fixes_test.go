package control

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// A sealer's client is named "sealer <name>": the name must not end up in the
// URL of a unix-socket daemon.
func TestUnixSocketWithSpacedComponent(t *testing.T) {
	s := NewServer("sealer", "a", "0.1.0", "tok")
	Add(s, "ping", "Ping", "", Read, func(context.Context, NoInput) (any, error) { return "pong", nil })
	sock := "unix://" + filepath.Join(t.TempDir(), "s.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Serve(ctx, l) }()

	c := NewClient("sealer a", sock, "tok")
	if st, err := c.Status(ctx); err != nil || st.Component != "sealer" {
		t.Fatalf("status: %+v %v", st, err)
	}
	if raw, err := c.Call(ctx, "ping", nil); err != nil || string(raw) != `"pong"` {
		t.Fatalf("call: %s %v", raw, err)
	}
}

func TestTrailingDataRefused(t *testing.T) {
	s := newTestServer()
	for _, raw := range []string{`{} {}`, `{"say":"x"} junk`, `{}]`} {
		if _, err := s.Call(context.Background(), "echo", json.RawMessage(raw)); err == nil || !strings.Contains(err.Error(), "arguments") {
			t.Fatalf("%s: %v", raw, err)
		}
	}
	if _, err := s.Call(context.Background(), "echo", json.RawMessage("{\"say\":\"x\"}\n ")); err != nil {
		t.Fatalf("trailing white space: %v", err)
	}
}

func TestMarkDestructive(t *testing.T) {
	s := NewServer("sealer", "a", "0.1.0", "tok")
	Add(s, "list", "List", "", Read, func(context.Context, NoInput) (any, error) { return nil, nil })
	Add(s, "remove", "Remove", "", Local, func(context.Context, NoInput) (any, error) { return nil, nil })
	s.MarkDestructive("remove")
	b, err := json.Marshal(s.Tools())
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got[0]["destructive"]; ok || got[1]["destructive"] != true {
		t.Fatalf("%s", b)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("an unknown tool was marked")
		}
	}()
	s.MarkDestructive("nope")
}
