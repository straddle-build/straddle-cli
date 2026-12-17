// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/straddle-build/straddle-cli/internal/client"
	"github.com/straddle-build/straddle-cli/internal/cliutil"
	"github.com/straddle-build/straddle-cli/internal/config"
)

const (
	mcpHTTPTimeout       = 120 * time.Second
	mcpMaxLineBytes      = 64 * 1024
	mcpMaxResponseBytes  = 16 * 1024 * 1024
	mcpMaxConcurrency    = 8
	mcpErrInvalidRequest = -32600
	mcpErrUpstream       = -32001
)

// Test seams for hermetic TLS unit tests. Production builds always pin the
// hosted Straddle MCP endpoint with default TLS transport; there is no
// STRADDLE_MCP_URL environment override so saved credentials cannot be
// redirected to another origin.
var (
	mcpEndpoint      = "https://mcp.straddle.com/mcp"
	mcpHTTPTransport http.RoundTripper
)

func newMCPCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Connect to Straddle's hosted MCP server",
		Long: `Connect coding agents and MCP clients to Straddle's hosted MCP server
(https://mcp.straddle.com/mcp) using your saved CLI credentials.`,
		RunE: parentNoSubcommandRunE(flags),
	}
	cmd.AddCommand(newMCPStdioCmd(flags))
	return cmd
}

func newMCPStdioCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "stdio",
		Short: "Forward MCP JSON-RPC messages over stdio to Straddle's hosted MCP server",
		Long: `Run a thin stdio-to-streamable-HTTP forwarder to https://mcp.straddle.com/mcp.

Reads your saved Straddle CLI credential from config.toml in-process (never
from STRADDLE_API_KEY), opens no listening TCP sockets, forwards newline-delimited
JSON-RPC messages over HTTPS POST, and exits cleanly when stdin closes.

Sandbox is the default environment. Pass --env production (or set
STRADDLE_ENVIRONMENT=production) to target Production in masked read-only mode
using the saved [environments.production] slot.

Only --env and --config apply. Requests are live. For tools that accept
accountId, pass it in the tool arguments.`,
		Example: `  straddle mcp stdio --env sandbox
  straddle mcp stdio --env production`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		// Override root PersistentPreRunE so profiles, --deliver, and account
		// resolution never run or emit non-JSON-RPC output to stdout.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			var unsupported string
			cmd.Flags().Visit(func(flag *pflag.Flag) {
				if flag.Name != "config" && flag.Name != "env" && flag.Name != "help" && unsupported == "" {
					unsupported = flag.Name
				}
			})
			if unsupported != "" {
				return usageErr(fmt.Errorf("--%s is not supported by 'straddle mcp stdio'; requests are live and only --env and --config apply", unsupported))
			}
			if cmd.Flags().Changed("env") || flags.environment != "" {
				env, err := config.ValidateEnvironment(flags.environment)
				if err != nil {
					return usageErr(err)
				}
				flags.environment = env
			}
			if rawEnv := strings.TrimSpace(os.Getenv("STRADDLE_ENVIRONMENT")); rawEnv != "" {
				if _, err := config.ValidateEnvironment(rawEnv); err != nil {
					return usageErr(err)
				}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMCPStdio(cmd, flags)
		},
	}
	return cmd
}

func runMCPStdio(cmd *cobra.Command, flags *rootFlags) error {
	cfg, err := flags.loadConfig()
	if err != nil {
		return err
	}

	env := cfg.Environment()
	apiKey, err := resolveMCPSavedKey(cfg, env)
	if err != nil {
		return err
	}

	if err := config.RequireSecureURL("MCP endpoint", mcpEndpoint); err != nil {
		return configErr(errors.New(redactMCPError(err.Error(), apiKey)))
	}

	fwd := &mcpForwarder{
		endpoint:  mcpEndpoint,
		http:      newMCPHTTPClient(),
		apiKey:    apiKey,
		env:       env,
		userAgent: client.UserAgent(Version(), "mcp"),
		out:       &syncWriter{w: cmd.OutOrStdout()},
		err:       &syncWriter{w: cmd.ErrOrStderr()},
	}
	defer fwd.http.CloseIdleConnections()

	baseCtx := cmd.Context()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx, stop := signal.NotifyContext(baseCtx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	return fwd.run(ctx, cmd.InOrStdin())
}

// MCP requires an explicit saved slot, even if another CLI command can
// authenticate with a legacy key or STRADDLE_API_KEY.
func resolveMCPSavedKey(cfg *config.Config, env string) (string, error) {
	hint := "straddle auth login --env sandbox"
	if env == config.EnvProduction {
		hint = "straddle auth set-token --env production --stdin"
	}
	key := strings.TrimSpace(cfg.Environments[env].APIKey)
	if key == "" {
		return "", authErr(fmt.Errorf("no saved %s credential; run '%s'", env, hint))
	}
	if claim, ok := config.KeyEnvironment(key); ok && claim != env {
		return "", authErr(fmt.Errorf("saved %s credential belongs to %s, not %s; run '%s'", env, claim, env, hint))
	}
	return key, nil
}

func newMCPHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   mcpHTTPTimeout,
		Transport: mcpHTTPTransport,
		// The Bearer token must reach only the pinned MCP endpoint.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type mcpForwarder struct {
	endpoint  string
	http      *http.Client
	apiKey    string
	env       string
	userAgent string

	out    *syncWriter
	err    *syncWriter
	cancel context.CancelCauseFunc

	headerMu        sync.RWMutex
	protocolVersion string
	sessionID       string
}

type mcpStdinLine struct {
	line      []byte
	oversized bool
	err       error
}

type mcpRPCEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

func (f *mcpForwarder) run(ctx context.Context, in io.Reader) (err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	f.cancel = cancel
	defer cancel(nil)
	linesCh := make(chan mcpStdinLine)
	go func() {
		defer close(linesCh)
		br := bufio.NewReaderSize(in, mcpMaxLineBytes)
		for {
			line, oversized, eof, err := readNDJSONLine(br, mcpMaxLineBytes)
			if err != nil {
				select {
				case linesCh <- mcpStdinLine{err: err}:
				case <-ctx.Done():
				}
				return
			}
			if len(line) > 0 || oversized {
				select {
				case linesCh <- mcpStdinLine{line: line, oversized: oversized}:
				case <-ctx.Done():
					return
				}
			}
			if eof {
				return
			}
		}
	}()

	sem := make(chan struct{}, mcpMaxConcurrency)
	var wg sync.WaitGroup
	defer func() {
		wg.Wait()
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded) {
			err = cause
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-linesCh:
			if !ok {
				return nil
			}
			if msg.err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("stdin read error: %s", redactMCPError(msg.err.Error(), f.apiKey))
			}
			if !msg.oversized && len(bytes.TrimSpace(msg.line)) == 0 {
				continue
			}

			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return nil
			}
			wg.Add(1)
			go func(payload []byte, oversized bool) {
				defer wg.Done()
				defer func() { <-sem }()
				if oversized {
					f.handleOversized(payload)
					return
				}
				f.forwardLine(ctx, payload)
			}(msg.line, msg.oversized)
		}
	}
}

// readNDJSONLine reads one newline-delimited line from br without buffering
// unbounded memory when a line exceeds maxBytes. On oversized lines, it retains
// the leading maxBytes prefix for id extraction and drains to the next '\n'.
func readNDJSONLine(br *bufio.Reader, maxBytes int) (line []byte, oversized bool, eof bool, err error) {
	capLimit := maxBytes + 2
	var buf []byte

	for {
		frag, rerr := br.ReadSlice('\n')
		if !oversized && len(frag) > 0 {
			remaining := capLimit - len(buf)
			if len(frag) > remaining {
				if remaining > 0 {
					buf = append(buf, frag[:remaining]...)
				}
				oversized = true
			} else {
				buf = append(buf, frag...)
			}
		}

		if rerr == nil {
			break
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			eof = true
			break
		}
		return nil, false, false, rerr
	}

	if !oversized {
		buf = bytes.TrimSuffix(buf, []byte("\n"))
		buf = bytes.TrimSuffix(buf, []byte("\r"))
		if len(buf) > maxBytes {
			oversized = true
		}
	}
	return buf, oversized, eof, nil
}

func (f *mcpForwarder) handleOversized(prefix []byte) {
	msg := fmt.Sprintf("request exceeds maximum size of %d bytes", mcpMaxLineBytes)
	if id, ok := extractJSONRPCIDFromPrefix(prefix); ok {
		f.writeSyntheticError(id, mcpErrInvalidRequest, msg)
		return
	}
	f.writeStderrLine(msg)
}

func (f *mcpForwarder) forwardLine(ctx context.Context, line []byte) {
	var env mcpRPCEnvelope
	if !utf8.Valid(line) || json.Unmarshal(line, &env) != nil || env.JSONRPC != "2.0" {
		f.writeSyntheticError(nil, mcpErrInvalidRequest, "expected a UTF-8 JSON-RPC 2.0 object")
		return
	}
	// Client responses to server requests also carry an id but expect no reply.
	reqID := env.ID
	if env.Method == "" {
		if !env.isResponse() {
			f.writeSyntheticError(reqID, mcpErrInvalidRequest, "invalid JSON-RPC message")
			return
		}
		reqID = nil
	}
	isInitialize := env.Method == "initialize"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.endpoint, bytes.NewReader(line))
	if err != nil {
		f.reportUpstreamFailure(reqID, fmt.Sprintf("Straddle MCP request failed: %s", redactMCPError(err.Error(), f.apiKey)))
		return
	}
	f.applyRequestHeaders(req)

	resp, err := f.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		f.reportUpstreamFailure(reqID, fmt.Sprintf("Straddle MCP request failed: %s", redactMCPError(err.Error(), f.apiKey)))
		return
	}
	// Don't drain an SSE connection after its result. The server may keep
	// it open indefinitely even though the request has completed.
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		f.headerMu.Lock()
		if f.sessionID != "" && f.sessionID == req.Header.Get("Mcp-Session-Id") {
			f.sessionID = ""
			f.protocolVersion = ""
		}
		f.headerMu.Unlock()
	}

	if resp.StatusCode == http.StatusAccepted {
		if len(reqID) > 0 {
			f.reportUpstreamFailure(reqID, "Straddle MCP server accepted the request without a reply")
		}
		return
	}

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		f.reportUpstreamFailure(reqID, fmt.Sprintf("Straddle MCP upstream returned unexpected redirect (HTTP %d)", resp.StatusCode))
		return
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		f.handleSuccessResponse(resp, reqID, isInitialize)
		return
	}

	body, truncated, err := readBoundedBody(resp.Body, mcpMaxResponseBytes)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		f.reportUpstreamFailure(reqID, fmt.Sprintf("Straddle MCP response read failed: %s", redactMCPError(err.Error(), f.apiKey)))
		return
	}
	var reply mcpRPCEnvelope
	if !truncated && utf8.Valid(body) && json.Unmarshal(body, &reply) == nil && reply.isResponse() && len(reply.Error) > 0 {
		f.writeCompactJSON(body, reqID)
		return
	}
	f.reportUpstreamFailure(reqID, f.statusErrorMessage(resp.StatusCode))
}

func (f *mcpForwarder) applyRequestHeaders(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+f.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", f.userAgent)
	if f.env == config.EnvProduction {
		req.Header.Set("X-Straddle-Environment", config.EnvProduction)
	}

	f.headerMu.RLock()
	protoVer := f.protocolVersion
	sid := f.sessionID
	f.headerMu.RUnlock()

	if protoVer != "" {
		req.Header.Set("Mcp-Protocol-Version", protoVer)
	}
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
}

func (f *mcpForwarder) handleSuccessResponse(resp *http.Response, reqID json.RawMessage, isInitialize bool) {
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))

	if mediaType == "text/event-stream" {
		if err := f.forwardSSE(resp, reqID, isInitialize); err != nil {
			f.reportUpstreamFailure(reqID, fmt.Sprintf("Straddle MCP event stream failed: %s", redactMCPError(err.Error(), f.apiKey)))
		}
		return
	}

	if mediaType != "" && mediaType != "application/json" {
		f.reportUpstreamFailure(reqID, fmt.Sprintf("Straddle MCP server returned unsupported content type %q", mediaType))
		return
	}

	body, truncated, err := readBoundedBody(resp.Body, mcpMaxResponseBytes)
	if err != nil {
		f.reportUpstreamFailure(reqID, fmt.Sprintf("Straddle MCP response read failed: %s", redactMCPError(err.Error(), f.apiKey)))
		return
	}
	if truncated {
		f.reportUpstreamFailure(reqID, fmt.Sprintf("Straddle MCP response exceeded %d bytes", mcpMaxResponseBytes))
		return
	}
	if len(reqID) == 0 && len(bytes.TrimSpace(body)) == 0 {
		return
	}
	f.forwardMessage(body, reqID, resp, isInitialize, false)
}

func (f *mcpForwarder) forwardSSE(resp *http.Response, reqID json.RawMessage, isInitialize bool) error {
	limited := &io.LimitedReader{R: resp.Body, N: mcpMaxResponseBytes + 1}
	br := bufio.NewReader(limited)
	var eventData bytes.Buffer

	flush := func() bool {
		data := bytes.TrimSpace(eventData.Bytes())
		eventData.Reset()
		return len(data) > 0 && f.forwardMessage(data, reqID, resp, isInitialize, true)
	}

	for {
		raw, err := br.ReadBytes('\n')
		if limited.N == 0 && br.Buffered() == 0 {
			return fmt.Errorf("response exceeded %d bytes", mcpMaxResponseBytes)
		}
		if len(raw) > 0 {
			line := bytes.TrimSuffix(raw, []byte("\n"))
			line = bytes.TrimSuffix(line, []byte("\r"))
			if len(line) == 0 {
				if flush() {
					return nil
				}
			} else if bytes.HasPrefix(line, []byte("data:")) {
				val := bytes.TrimPrefix(line, []byte("data:"))
				val = bytes.TrimPrefix(val, []byte(" "))
				eventData.Write(val)
				eventData.WriteByte('\n')
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if !flush() && len(reqID) > 0 {
					return errors.New("stream ended before the reply")
				}
				return nil
			}
			return err
		}
	}
}

// A POST stream may carry progress or server requests before its single
// response. Stop at the response so a later disconnect can't answer twice.
func (f *mcpForwarder) forwardMessage(raw []byte, reqID json.RawMessage, resp *http.Response, isInitialize, stream bool) bool {
	var msg mcpRPCEnvelope
	if !utf8.Valid(raw) || json.Unmarshal(raw, &msg) != nil || msg.JSONRPC != "2.0" {
		f.reportUpstreamFailure(reqID, "Straddle MCP server returned invalid JSON-RPC")
		return true
	}
	if stream && msg.Method != "" {
		f.writeCompactJSON(raw, nil)
		return false
	}
	if !msg.isResponse() {
		f.reportUpstreamFailure(reqID, "Straddle MCP server returned no JSON-RPC response")
		return true
	}
	if isInitialize && len(msg.Result) > 0 {
		f.recordInitializeResponse(msg.Result, resp.Header.Get("Mcp-Session-Id"))
	}
	f.writeCompactJSON(raw, reqID)
	return true
}

func (f *mcpForwarder) writeCompactJSON(raw []byte, reqID json.RawMessage) {
	if bytes.Contains(raw, []byte(f.apiKey)) {
		f.reportUpstreamFailure(reqID, "Straddle MCP server returned a credential in the response")
		return
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		f.reportUpstreamFailure(reqID, "Straddle MCP server returned invalid JSON")
		return
	}
	compact.WriteByte('\n')
	f.writeLine(compact.Bytes())
}

func (f *mcpForwarder) reportUpstreamFailure(reqID json.RawMessage, msg string) {
	safe := redactMCPError(msg, f.apiKey)
	if len(reqID) > 0 {
		f.writeSyntheticError(reqID, mcpErrUpstream, safe)
		return
	}
	f.writeStderrLine(safe)
}

func (f *mcpForwarder) writeSyntheticError(reqID json.RawMessage, code int, msg string) {
	type rpcErrObj struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	type rpcErrResp struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   rpcErrObj       `json:"error"`
	}
	encoded, err := json.Marshal(rpcErrResp{
		JSONRPC: "2.0",
		ID:      reqID,
		Error: rpcErrObj{
			Code:    code,
			Message: redactMCPError(msg, f.apiKey),
		},
	})
	if err != nil {
		f.writeStderrLine(redactMCPError(msg, f.apiKey))
		return
	}
	encoded = append(encoded, '\n')
	f.writeLine(encoded)
}

func (f *mcpForwarder) writeLine(line []byte) {
	if _, err := f.out.Write(line); err != nil {
		f.cancel(fmt.Errorf("stdout write error: %s", redactMCPError(err.Error(), f.apiKey)))
	}
}

func (f *mcpForwarder) writeStderrLine(msg string) {
	line := strings.ReplaceAll(redactMCPError(msg, f.apiKey), "\n", " ")
	_, _ = io.WriteString(f.err, line+"\n")
}

func (f *mcpForwarder) statusErrorMessage(status int) string {
	envLabel := "Sandbox"
	if f.env == config.EnvProduction {
		envLabel = "Production"
	}
	switch status {
	case http.StatusUnauthorized:
		if f.env == config.EnvProduction {
			return "Straddle Production rejected the saved API key (revoked or wrong environment). Run 'straddle auth set-token --env production --stdin'."
		}
		return "Straddle Sandbox rejected the saved API key (revoked or wrong environment). Run 'straddle auth login --env sandbox'."
	case http.StatusForbidden:
		return fmt.Sprintf("The saved Straddle %s API key is not allowed to read customers.", envLabel)
	case http.StatusServiceUnavailable:
		return fmt.Sprintf("Straddle could not verify the saved %s API key (upstream verification unavailable); try again.", envLabel)
	default:
		text := http.StatusText(status)
		if text != "" {
			return fmt.Sprintf("Straddle MCP server returned HTTP %d (%s).", status, text)
		}
		return fmt.Sprintf("Straddle MCP server returned HTTP %d.", status)
	}
}

func (f *mcpForwarder) recordInitializeResponse(result json.RawMessage, sessionID string) {
	var negotiated struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(result, &negotiated) != nil || !isSafeHeaderValue(negotiated.ProtocolVersion) {
		return
	}
	if !isSafeHeaderValue(sessionID) {
		sessionID = ""
	}
	f.headerMu.Lock()
	f.protocolVersion = negotiated.ProtocolVersion
	f.sessionID = sessionID
	f.headerMu.Unlock()
}

func readBoundedBody(r io.Reader, maxBytes int64) (body []byte, truncated bool, err error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > maxBytes {
		return data[:maxBytes], true, nil
	}
	return data, false, nil
}

func (msg mcpRPCEnvelope) isResponse() bool {
	if msg.JSONRPC != "2.0" || msg.Method != "" || len(msg.ID) == 0 {
		return false
	}
	if len(msg.Error) != 0 {
		return len(msg.Result) == 0 && msg.Error[0] == '{'
	}
	return len(msg.Result) != 0
}

// extractJSONRPCIDFromPrefix recovers a top-level JSON-RPC "id" from an
// oversized line prefix that was truncated before its closing brace.
func extractJSONRPCIDFromPrefix(prefix []byte) (json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(prefix))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, false
	}

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, false
		}
		if key == "id" {
			var rawID json.RawMessage
			if err := dec.Decode(&rawID); err != nil {
				return nil, false
			}
			// A numeric id at the cut could be only the first digits of
			// another request's id. Don't answer the wrong request.
			if dec.InputOffset() == int64(len(prefix)) && rawID[0] != '"' {
				return nil, false
			}
			return rawID, true
		}
		var discard json.RawMessage
		if err := dec.Decode(&discard); err != nil {
			return nil, false
		}
	}
	return nil, false
}

func isSafeHeaderValue(v string) bool {
	if v == "" || len(v) > 256 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

func redactMCPError(msg, apiKey string) string {
	redacted := cliutil.RedactCredentials(msg)
	if apiKey != "" {
		redacted = strings.ReplaceAll(redacted, apiKey, "[REDACTED]")
	}
	return redacted
}
