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

	"github.com/spf13/cobra"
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
using the saved [environments.production] slot.`,
		Example: `  straddle mcp stdio
  straddle mcp stdio --env production`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		// Override root PersistentPreRunE so profiles, --deliver, and account
		// resolution never run or emit non-JSON-RPC output to stdout.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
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

// resolveMCPSavedKey loads the saved API key for env from config.toml only,
// never falling back to STRADDLE_API_KEY. Production strictly requires the
// [environments.production] slot with no legacy fallback.
func resolveMCPSavedKey(cfg *config.Config, env string) (string, error) {
	if env == config.EnvProduction {
		cred, ok := cfg.Environments[config.EnvProduction]
		key := strings.TrimSpace(cred.APIKey)
		if !ok || key == "" {
			return "", authErr(errors.New("no saved production credential; run 'straddle auth set-token --env production --stdin'"))
		}
		if err := config.ValidateKeyEnvironment(config.EnvProduction, key); err != nil {
			claim, _ := config.KeyEnvironment(key)
			return "", authErr(fmt.Errorf("saved production credential belongs to %s, not production; run 'straddle auth set-token --env production --stdin'", claim))
		}
		return key, nil
	}

	key, err := cfg.SavedKeyForEnvironment(config.EnvSandbox)
	if err != nil {
		if errors.Is(err, config.ErrEnvironmentMismatch) {
			return "", authErr(errors.New("saved sandbox credential belongs to production, not sandbox; run 'straddle auth login'"))
		}
		return "", authErr(errors.New(redactMCPError(err.Error(), "")))
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "", authErr(errors.New("no saved sandbox credential; run 'straddle auth login'"))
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

	out *syncWriter
	err *syncWriter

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
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (f *mcpForwarder) run(ctx context.Context, in io.Reader) error {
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
	defer wg.Wait()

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
				f.writeStderrLine(fmt.Sprintf("stdin read error: %s", redactMCPError(msg.err.Error(), f.apiKey)))
				return msg.err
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
	_ = json.Unmarshal(line, &env)
	reqID := normalizeRawID(env.ID)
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
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if sid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); isSafeHeaderValue(sid) {
		f.headerMu.Lock()
		f.sessionID = sid
		f.headerMu.Unlock()
	}

	if resp.StatusCode == http.StatusAccepted {
		return
	}

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		f.reportUpstreamFailure(reqID, fmt.Sprintf("Straddle MCP upstream returned unexpected redirect (HTTP %d)", resp.StatusCode))
		return
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		f.handleSuccessResponse(resp, reqID, isInitialize)
		if isInitialize {
			f.recordInitializeRequestVersion(env.Params)
		}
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
	if !truncated && isJSONRPCResponseObject(body) {
		f.writeCompactJSON(body, reqID, false)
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
		if err := f.forwardSSE(resp.Body, isInitialize); err != nil {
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
	if len(bytes.TrimSpace(body)) == 0 {
		return
	}
	f.writeCompactJSON(body, reqID, isInitialize)
}

func (f *mcpForwarder) forwardSSE(body io.Reader, isInitialize bool) error {
	br := bufio.NewReader(io.LimitReader(body, mcpMaxResponseBytes))
	var eventData [][]byte

	flush := func() {
		if len(eventData) == 0 {
			return
		}
		joined := bytes.TrimSpace(bytes.Join(eventData, []byte("\n")))
		eventData = eventData[:0]
		if len(joined) == 0 {
			return
		}
		f.writeCompactJSON(joined, nil, isInitialize)
	}

	for {
		raw, err := br.ReadBytes('\n')
		if len(raw) > 0 {
			line := bytes.TrimSuffix(raw, []byte("\n"))
			line = bytes.TrimSuffix(line, []byte("\r"))
			if len(line) == 0 {
				flush()
			} else if bytes.HasPrefix(line, []byte("data:")) {
				val := bytes.TrimPrefix(line, []byte("data:"))
				val = bytes.TrimPrefix(val, []byte(" "))
				eventData = append(eventData, val)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				flush()
				return nil
			}
			return err
		}
	}
}

func (f *mcpForwarder) writeCompactJSON(raw []byte, reqID json.RawMessage, isInitialize bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		f.reportUpstreamFailure(reqID, "Straddle MCP server returned invalid JSON")
		return
	}
	if isInitialize {
		f.recordInitializeResponseVersion(compact.Bytes())
	}
	compact.WriteByte('\n')
	if _, err := f.out.Write(compact.Bytes()); err != nil {
		f.writeStderrLine(fmt.Sprintf("stdout write error: %s", redactMCPError(err.Error(), f.apiKey)))
	}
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
	if _, err := f.out.Write(encoded); err != nil {
		f.writeStderrLine(fmt.Sprintf("stdout write error: %s", redactMCPError(err.Error(), f.apiKey)))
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
		return "Straddle Sandbox rejected the saved API key (revoked or wrong environment). Run 'straddle auth login'."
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

func (f *mcpForwarder) recordInitializeRequestVersion(params json.RawMessage) {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	if ver := strings.TrimSpace(p.ProtocolVersion); isSafeHeaderValue(ver) {
		f.headerMu.Lock()
		if f.protocolVersion == "" {
			f.protocolVersion = ver
		}
		f.headerMu.Unlock()
	}
}

func (f *mcpForwarder) recordInitializeResponseVersion(respBody []byte) {
	var r struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if err := json.Unmarshal(respBody, &r); err != nil {
		return
	}
	if ver := strings.TrimSpace(r.Result.ProtocolVersion); isSafeHeaderValue(ver) {
		f.headerMu.Lock()
		f.protocolVersion = ver
		f.headerMu.Unlock()
	}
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

func isJSONRPCResponseObject(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var obj struct {
		JSONRPC string          `json:"jsonrpc"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return false
	}
	return obj.JSONRPC == "2.0" && (len(obj.Result) > 0 || len(obj.Error) > 0)
}

func normalizeRawID(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	return trimmed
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
			id := normalizeRawID(rawID)
			if len(id) == 0 {
				return nil, false
			}
			return id, true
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
