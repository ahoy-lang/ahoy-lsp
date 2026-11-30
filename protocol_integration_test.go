package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.lsp.dev/protocol"
)

func TestLSPHelperProcess(t *testing.T) {
	if os.Getenv("AHOY_LSP_TEST_HELPER") != "1" {
		return
	}
	main()
	os.Exit(0)
}

type testLSPClient struct {
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	reader        *bufio.Reader
	stderr        *strings.Builder
	writeMu       sync.Mutex
	nextID        int
	mu            sync.Mutex
	responses     map[int]chan map[string]interface{}
	notifications chan map[string]interface{}
	readErr       chan error
}

func startTestLSP(t *testing.T) *testLSPClient {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestLSPHelperProcess$")
	cmd.Env = append(os.Environ(), "AHOY_LSP_TEST_HELPER=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := &strings.Builder{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	client := &testLSPClient{
		cmd: cmd, stdin: stdin, reader: bufio.NewReader(stdout), stderr: stderr,
		responses: make(map[int]chan map[string]interface{}), notifications: make(chan map[string]interface{}, 64), readErr: make(chan error, 1),
	}
	go client.readLoop()
	return client
}

func (c *testLSPClient) readLoop() {
	for {
		message, err := c.read()
		if err != nil {
			c.readErr <- err
			return
		}
		if id, ok := message["id"].(float64); ok {
			c.mu.Lock()
			ch := c.responses[int(id)]
			c.mu.Unlock()
			if ch != nil {
				ch <- message
			}
			continue
		}
		c.notifications <- message
	}
}

func (c *testLSPClient) send(method string, params interface{}, notification bool) int {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	id := 0
	if !notification {
		c.nextID++
		id = c.nextID
	}
	message := map[string]interface{}{"jsonrpc": "2.0", "method": method}
	if params != nil {
		message["params"] = params
	}
	if !notification {
		message["id"] = id
	}
	body, _ := json.Marshal(message)
	if _, err := fmt.Fprintf(c.stdin, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return id
	}
	_, _ = c.stdin.Write(body)
	return id
}

func (c *testLSPClient) read() (map[string]interface{}, error) {
	length := -1
	for {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Content-Length") {
			return nil, fmt.Errorf("non-protocol stdout line: %q", line)
		}
		length, err = strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil {
			return nil, err
		}
	}
	if length < 0 {
		return nil, fmt.Errorf("missing Content-Length")
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(c.reader, body); err != nil {
		return nil, err
	}
	var message map[string]interface{}
	if err := json.Unmarshal(body, &message); err != nil {
		return nil, err
	}
	return message, nil
}

func (c *testLSPClient) request(method string, params interface{}, timeout time.Duration) (map[string]interface{}, time.Duration, error) {
	start := time.Now()
	response := make(chan map[string]interface{}, 1)
	c.mu.Lock()
	id := c.nextID + 1
	c.responses[id] = response
	c.mu.Unlock()
	if sentID := c.send(method, params, false); sentID != id {
		return nil, time.Since(start), fmt.Errorf("unexpected request id %d != %d", sentID, id)
	}
	select {
	case message := <-response:
		c.mu.Lock()
		delete(c.responses, id)
		c.mu.Unlock()
		return message, time.Since(start), nil
	case err := <-c.readErr:
		return nil, time.Since(start), err
	case <-time.After(timeout):
		c.mu.Lock()
		delete(c.responses, id)
		c.mu.Unlock()
		return nil, time.Since(start), fmt.Errorf("timeout waiting for %s", method)
	}
}

func TestProtocolFramingLexicalDiagnosticsAndCleanExit(t *testing.T) {
	client := startTestLSP(t)
	defer func() {
		_ = client.stdin.Close()
		_ = client.cmd.Process.Kill()
	}()
	_, elapsed, err := client.request("initialize", map[string]interface{}{
		"processId": os.Getpid(), "rootUri": "file:///tmp", "capabilities": map[string]interface{}{},
	}, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed > time.Second {
		t.Fatalf("initialize too slow: %s", elapsed)
	}
	client.send("initialized", map[string]interface{}{}, true)
	badURI := "file:///tmp/ahoy-protocol-bad.ahoy"
	client.send("textDocument/didOpen", map[string]interface{}{"textDocument": map[string]interface{}{
		"uri": badURI, "languageId": "ahoy", "version": 1,
		"text": "program p\n@ main || do\n\tx: int = 1 § 2\n$\n",
	}}, true)
	_, elapsed, err = client.request("textDocument/completion", map[string]interface{}{
		"textDocument": map[string]interface{}{"uri": badURI}, "position": map[string]interface{}{"line": 1, "character": 2},
	}, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("completion blocked behind didOpen: %s", elapsed)
	}

	// Read until the asynchronously published lexical diagnostic arrives.
	diagnosticSeen := false
	deadline := time.After(3 * time.Second)
	for !diagnosticSeen {
		select {
		case message := <-client.notifications:
			if message["method"] != "textDocument/publishDiagnostics" {
				continue
			}
			params, _ := message["params"].(map[string]interface{})
			diagnostics, _ := params["diagnostics"].([]interface{})
			for _, raw := range diagnostics {
				diagnostic, _ := raw.(map[string]interface{})
				if text, _ := diagnostic["message"].(string); strings.Contains(text, "Unknown character") {
					diagnosticSeen = true
				}
			}
		case err := <-client.readErr:
			t.Fatalf("invalid LSP framing: %v", err)
		case <-deadline:
			t.Fatal("lexical diagnostic was not published")
		}
	}
	_, _, err = client.request("shutdown", nil, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	client.send("exit", nil, true)
	_ = client.stdin.Close()
	done := make(chan error, 1)
	go func() { done <- client.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unclean shutdown: %v; stderr=%s", err, client.stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not exit after exit notification")
	}
}

func TestDispatchDoesNotBlockReadLoop(t *testing.T) {
	s := NewServer(&stubConn{done: make(chan struct{})})
	src := "program p\n@ main || do\n\tx: int = 1\n$\n"
	doc := featureDocument(t, src)
	s.documents[doc.URI] = doc
	req := reviewCall(t, protocol.MethodTextDocumentDocumentSymbol, map[string]interface{}{"textDocument": map[string]interface{}{"uri": string(doc.URI)}})
	replied := make(chan struct{})
	start := time.Now()
	if err := s.Dispatch(context.Background(), func(context.Context, interface{}, error) error { close(replied); return nil }, req); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("dispatch blocked for %s", elapsed)
	}
	select {
	case <-replied:
	case <-time.After(time.Second):
		t.Fatal("worker did not reply")
	}
}
