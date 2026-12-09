// Package control is protocol v1, how the filharmony daemons are driven
// (README.md has the spec). Each daemon describes its own tools, so front ends
// need no change when a daemon gains one.
package control

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
)

// Protocol is the version this package speaks.
const Protocol = 1

// maxBody caps a call's arguments.
const maxBody = 1 << 20

// Kind is how much a tool can change.
type Kind string

const (
	Read   Kind = "read"   // nothing
	Local  Kind = "local"  // the daemon's own state or jobs, nothing on chain
	Spends Kind = "spends" // sends a chain message that moves funds; clients should ask first
)

// Tool describes one operation, as GET /v1/tools lists it.
type Tool struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	Desc  string `json:"desc"`
	Kind  Kind   `json:"kind"`
	// Destructive marks a tool that deletes files or stops a duty; front ends
	// ask before running it, as they do for Spends.
	Destructive bool               `json:"destructive,omitempty"`
	InputSchema *jsonschema.Schema `json:"input_schema"`

	call func(ctx context.Context, raw json.RawMessage) (any, error)
}

// Status is a daemon's answer to GET /v1/status.
type Status struct {
	Component string    `json:"component"` // wdpost, winpost, sealer
	Name      string    `json:"name"`      // instance name, e.g. the sealer's
	Version   string    `json:"version"`
	Protocol  int       `json:"protocol"`
	Listen    string    `json:"listen,omitempty"` // where the daemon serves this protocol
	StartedAt time.Time `json:"started_at"`
	Uptime    string    `json:"uptime"`
	Healthy   bool      `json:"healthy"`
	Problems  []string  `json:"problems,omitempty"`
	Detail    any       `json:"detail,omitempty"`
}

// Server serves a daemon's tools.
type Server struct {
	Component, Name, Version string
	// Health reports problems (none means healthy) and a component-specific
	// detail for /v1/status.
	Health func(ctx context.Context) (problems []string, detail any)

	started time.Time
	listen  string
	token   string
	tools   []Tool
}

// NewServer returns a server that requires token on every request.
func NewServer(component, name, version, token string) *Server {
	return &Server{Component: component, Name: name, Version: version, token: token, started: time.Now()}
}

// Add registers a tool. Its input schema is inferred from In.
func Add[In any](s *Server, name, title, desc string, kind Kind, f func(context.Context, In) (any, error)) {
	schema, err := jsonschema.For[In](nil)
	if err != nil {
		panic(fmt.Sprintf("tool %s: input schema: %v", name, err))
	}
	s.tools = append(s.tools, Tool{
		Name: name, Title: title, Desc: desc, Kind: kind, InputSchema: schema,
		call: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var in In
			if len(raw) > 0 && string(raw) != "null" {
				// A misspelled argument must not silently fall back to its
				// default (a cap, or sector 0).
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&in); err != nil {
					return nil, fmt.Errorf("arguments: %w", err)
				}
				if _, err := dec.Token(); err != io.EOF {
					return nil, errors.New("arguments: unexpected data after the JSON object")
				}
			}
			return f(ctx, in)
		},
	})
}

// MarkDestructive flags registered tools as destructive.
func (s *Server) MarkDestructive(names ...string) {
	for _, name := range names {
		i := slices.IndexFunc(s.tools, func(t Tool) bool { return t.Name == name })
		if i < 0 {
			panic("MarkDestructive: unknown tool " + name)
		}
		s.tools[i].Destructive = true
	}
}

// NoInput is the input of a tool without arguments.
type NoInput struct{}

// Tools returns the registered tools.
func (s *Server) Tools() []Tool { return s.tools }

// Call runs a tool in process, as POST /v1/call does.
func (s *Server) Call(ctx context.Context, name string, raw json.RawMessage) (any, error) {
	for _, t := range s.tools {
		if t.Name == name {
			return t.call(ctx, raw)
		}
	}
	return nil, fmt.Errorf("unknown tool %s", name)
}

// Status builds the /v1/status answer.
func (s *Server) Status(ctx context.Context) *Status {
	st := &Status{Component: s.Component, Name: s.Name, Version: s.Version, Protocol: Protocol,
		Listen: s.listen, StartedAt: s.started.UTC(), Uptime: time.Since(s.started).Round(time.Second).String(), Healthy: true}
	if s.Health != nil {
		st.Problems, st.Detail = s.Health(ctx)
		st.Healthy = len(st.Problems) == 0
	}
	return st
}

// Handler serves the protocol.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.Status(r.Context()))
	})
	mux.HandleFunc("GET /v1/tools", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.tools)
	})
	mux.HandleFunc("POST /v1/call/{tool}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("tool")
		var t *Tool
		for i := range s.tools {
			if s.tools[i].Name == name {
				t = &s.tools[i]
			}
		}
		if t == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown tool " + name})
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if len(raw) > maxBody {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "arguments too large"})
			return
		}
		out, err := t.call(r.Context(), raw)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"result": out})
	})
	return s.auth(mux)
}

// auth requires the bearer token; the token is never echoed.
func (s *Server) auth(next http.Handler) http.Handler {
	want := []byte("Bearer " + s.token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if s.token == "" || subtle.ConstantTimeCompare(got, want) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// Listen opens addr: "host:port", or "unix:///path" (mode 0600; a leftover
// socket is removed, so call it only while holding the state dir lock).
func Listen(addr string) (net.Listener, error) {
	if path, ok := strings.CutPrefix(addr, "unix://"); ok {
		_ = os.Remove(path)
		l, err := net.Listen("unix", path)
		if err != nil {
			return nil, err
		}
		if err := os.Chmod(path, 0o600); err != nil {
			l.Close()
			return nil, err
		}
		return l, nil
	}
	return net.Listen("tcp", addr)
}

// Serve serves the protocol on l until ctx ends.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	s.listen = l.Addr().String()
	if l.Addr().Network() == "unix" {
		s.listen = "unix://" + s.listen
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Printf("control: %s on %s", s.Component, l.Addr())
	if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
