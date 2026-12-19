package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const debugHTTPTimeout = 10 * time.Second

func runDebug(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var (
		adminAddr string
		sender    string
	)

	fs := flag.NewFlagSet("world debug", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&adminAddr, "admin-addr", "http://127.0.0.1:8081", "shard admin HTTP base URL or host:port")
	fs.StringVar(&sender, "sender", "debug", "sender identity for debug command injection")

	if err := fs.Parse(args); err != nil {
		return errUsage
	}

	rest := fs.Args()
	if len(rest) == 0 {
		printDebugUsage(stderr)
		return errUsage
	}

	base := normalizeBaseURL(adminAddr)

	switch rest[0] {
	case "info":
		return httpGetPretty(ctx, base+"/debug/info", stdout)
	case "state":
		return httpGetPretty(ctx, base+"/debug/state", stdout)
	case "schema":
		return httpGetPretty(ctx, base+"/schema", stdout)
	case "metrics":
		return httpGetRaw(ctx, base+"/metrics", stdout)
	case "command":
		return runDebugCommand(ctx, base, sender, rest[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "world debug: unknown subcommand %q\n\n", rest[0])
		printDebugUsage(stderr)

		return errUsage
	}
}

func runDebugCommand(
	ctx context.Context,
	base, sender string,
	args []string,
	stdout, stderr io.Writer,
) error {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "usage: world debug [flags] command <name> [json-body]")
		return errUsage
	}

	bodyJSON := json.RawMessage(`{}`)
	if len(args) >= 2 {
		bodyJSON = json.RawMessage(args[1])
	}

	payload, err := json.Marshal(struct {
		Name   string          `json:"name"`
		Sender string          `json:"sender"`
		Body   json.RawMessage `json:"body"`
	}{
		Name:   args[0],
		Sender: sender,
		Body:   bodyJSON,
	})
	if err != nil {
		return fmt.Errorf("encode debug command: %w", err)
	}

	return httpPostPretty(ctx, base+"/debug/command", payload, stdout)
}

func normalizeBaseURL(addr string) string {
	addr = strings.TrimRight(addr, "/")
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return addr
	}

	return "http://" + normalizeClientAddr(addr)
}

func httpGetRaw(ctx context.Context, url string, out io.Writer) error {
	raw, err := doDebugRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}

	_, err = out.Write(raw)

	return err
}

func httpGetPretty(ctx context.Context, url string, out io.Writer) error {
	raw, err := doDebugRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}

	return writePrettyJSON(out, raw)
}

func httpPostPretty(ctx context.Context, url string, body []byte, out io.Writer) error {
	raw, err := doDebugRequest(ctx, http.MethodPost, url, body)
	if err != nil {
		return err
	}

	return writePrettyJSON(out, raw)
}

func doDebugRequest(ctx context.Context, method, url string, body []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, debugHTTPTimeout)
	defer cancel()

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, err
	}

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	return raw, nil
}

func writePrettyJSON(out io.Writer, raw []byte) error {
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		_, writeErr := out.Write(raw)
		return writeErr
	}

	buf.WriteByte('\n')
	_, err := out.Write(buf.Bytes())

	return err
}

func printDebugUsage(w io.Writer) {
	fmt.Fprint(w, `Usage:
  world debug [--admin-addr URL] info
  world debug [--admin-addr URL] state
  world debug [--admin-addr URL] schema
  world debug [--admin-addr URL] metrics
  world debug [--admin-addr URL] [--sender ID] command <name> [json-body]
`)
}
