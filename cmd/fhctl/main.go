// Command fhctl drives a filharmony miner assembly from the shell.
//
//	fhctl [-config ctl.toml] status            system status of every daemon
//	fhctl [-config ctl.toml] tools             the tools, by component
//	fhctl [-config ctl.toml] <tool> [json]     call a tool
//
// Tools that spend FIL, delete files or stop a duty ask for confirmation
// unless -yes is given.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/dire-states/filharmony-common/assembly"
	"github.com/dire-states/filharmony-common/config"
	"github.com/dire-states/filharmony-common/control"
)

func main() {
	configPath := flag.String("config", "", "path to the config file (default ctl.toml next to the executable, in its parent dir, or in ../run)")
	yes := flag.Bool("yes", false, "don't ask before tools that spend FIL, delete files or stop a duty")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: fhctl [-config ctl.toml] [-yes] status | tools | <tool> [json-args]")
		fmt.Fprintln(os.Stderr, "experimental software: built for a private test network, not audited; do not use on mainnet")
		flag.PrintDefaults()
	}
	flag.Parse()
	log.SetFlags(0)
	log.SetPrefix("fhctl: ")
	if flag.NArg() < 1 {
		flag.Usage()
		os.Exit(2)
	}
	path := *configPath
	if path == "" {
		p, err := config.DefaultPath("ctl.toml")
		if err != nil {
			log.Fatal(err)
		}
		path = p
	}
	cfg, err := assembly.LoadFrontend(path, "")
	if err != nil {
		log.Fatal(err)
	}
	a, err := assembly.New(&cfg.Assembly, cfg.StateDir)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd, args := flag.Arg(0), flag.Args()[1:]
	var out any
	switch cmd {
	case "status":
		st := a.SystemStatus(ctx)
		out = st
		defer func() {
			if !st.Healthy {
				os.Exit(1)
			}
		}()
	case "tools":
		a.Refresh(ctx)
		var lines []string
		for _, t := range a.Tools() {
			where := t.Component
			if len(t.Sealers) > 0 {
				where += " " + strings.Join(t.Sealers, ",")
			}
			lines = append(lines, fmt.Sprintf("%-24s %-6s %-16s %s", t.Name, t.Kind, where, t.Title))
		}
		fmt.Println(strings.Join(lines, "\n"))
		return
	default:
		a.Refresh(ctx)
		raw := json.RawMessage("{}")
		if len(args) > 1 {
			// Flags go before the tool: "-yes" here would be silently dropped.
			log.Fatalf("unexpected argument %q: a tool takes one JSON argument, and flags go before the tool name", args[1])
		}
		if len(args) > 0 {
			if !json.Valid([]byte(args[0])) {
				log.Fatalf("arguments are not valid JSON: %s", args[0])
			}
			raw = json.RawMessage(args[0])
		}
		if prompt := question(a.Tools(), cmd); prompt != "" && !*yes && !confirm(prompt) {
			log.Fatal("not sent")
		}
		res, err := a.Call(ctx, cmd, raw)
		if err != nil {
			if _, ok := errors.AsType[*control.NotConfiguredError](err); ok {
				log.Fatalf("%v (see %s)", err, path)
			}
			log.Fatal(err)
		}
		out = res
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(string(b))
}

// question is what to ask before running tool cmd, or "" for a tool that
// needs no confirmation. A tool we couldn't look up (its daemon didn't answer
// and nothing is cached) is treated as spending: the call may still get
// through.
func question(tools []assembly.Tool, cmd string) string {
	for _, t := range tools {
		if t.Name != cmd {
			continue
		}
		switch {
		case t.Kind == control.Spends:
			return fmt.Sprintf("%s sends a message that spends FIL. Go on? [y/N] ", cmd)
		case t.Destructive:
			return fmt.Sprintf("%s deletes files or stops a duty. Go on? [y/N] ", cmd)
		}
		return ""
	}
	return fmt.Sprintf("%s could not be looked up; it may send a message that spends FIL. Go on? [y/N] ", cmd)
}

func confirm(prompt string) bool {
	fmt.Fprint(os.Stderr, prompt)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(line), "y")
}
