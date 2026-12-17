// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.
package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"

	"github.com/straddle-build/straddle-cli/internal/client"
	"github.com/straddle-build/straddle-cli/internal/cliutil"
	"github.com/straddle-build/straddle-cli/internal/config"
	"github.com/straddle-build/straddle-cli/internal/store"
	"github.com/straddle-build/straddle-cli/internal/straddleacct"
)

const (
	webhookListenURL            = "wss://sandbox.straddle.com/v1/webhooks/listen"
	webhookListenForwardTimeout = 10 * time.Second
	webhookListenDialTimeout    = 15 * time.Second
	webhookListenProbeTimeout   = 2 * time.Second
	maxWebhookListenFrameBytes  = 256 << 10
	maxWebhookListenQueue       = 16
	zeroUUID                    = "00000000-0000-0000-0000-000000000000"
)

var (
	webhookListenRetryDelays     = []time.Duration{time.Second, 3 * time.Second}
	webhookListenReconnectDelays = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	webhookEventTypeRE           = regexp.MustCompile(`^[a-z][a-z0-9_]*\.(created|event)\.v[0-9]+$`)
	webhookSafeStatusRE          = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	webhookSafeReturnCodeRE      = regexp.MustCompile(`^[A-Z0-9_]{1,16}$`)
	webhookTargetSchemeRE        = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)
)

type webhookForwardTarget struct {
	postURL  string
	origin   string
	hostPort string
}

type webhookForwarder struct {
	target     webhookForwardTarget
	timeout    time.Duration
	http       *http.Client
	key        []byte
	rawSecret  string
	reusedEnv  bool
	secretOpts webhookSecretOptions
}

func newWebhookListenCmd(flags *rootFlags) *cobra.Command {
	return newWebhookListenCmdWithTarget(flags, webhookListenURL, nil)
}

func newWebhookListenCmdWithTarget(flags *rootFlags, streamURL string, streamTLS *tls.Config) *cobra.Command {
	var secretOpts webhookSecretOptions
	cmd := &cobra.Command{
		Use:   "listen [url]",
		Short: "Watch live Sandbox webhook events or forward them to a local handler",
		Long: `Listen connects to Straddle's Sandbox webhook stream using your Sandbox API
key. With no argument it prints one line of metadata per event. With a
loopback URL it also POSTs each raw event payload to that handler, signed
with a Standard Webhooks secret.

The URL can be a port (3001), a port and path (3001/webhooks), a loopback
host and port (localhost:3001/webhooks, 127.0.0.1:3001/webhooks,
[::1]:3001/webhooks), or a full http or https loopback URL.

Forwarding needs a signing secret (whsec_...). The secret comes from
STRADDLE_WEBHOOK_SECRET, or stdin with --secret-stdin. --write-env <path>
saves the secret to an env file (generating one if none is configured),
reuses a valid secret already saved there, and replaces it only with
--force. The secret and the signatures are never printed.

The stream is live and best effort with no replay. Listen runs only against
Sandbox, rejects custom API origins, proxies, redirects, and active account
selections, and never prints payloads, tokens, or signing headers.`,
		Example: `  # Watch events as they arrive
  straddle webhook listen

  # Forward to a local handler, saving a signing secret in .env
  straddle webhook listen 3001/api/webhooks/straddle --write-env .env

  # Forward with the secret already exported as STRADDLE_WEBHOOK_SECRET
  straddle webhook listen http://localhost:3001/api/webhooks/straddle`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWebhookListenCmd(cmd, flags, args, secretOpts, streamURL, streamTLS)
		},
	}
	secretOpts.addFlags(cmd)
	return cmd
}

func runWebhookListenCmd(cmd *cobra.Command, flags *rootFlags, args []string, secretOpts webhookSecretOptions, streamURL string, streamTLS *tls.Config) error {
	if flags.deliverBuf != nil || (flags.deliverSpec != "" && flags.deliverSink.Scheme != "" && flags.deliverSink.Scheme != "stdout") {
		flags.deliverBuf = nil
		return usageErr(errors.New("webhook listen only writes to stdout and does not support --deliver sinks"))
	}
	writeEnvPassed := cmd.Flags().Changed("write-env")
	if secretOpts.writeEnv != "" && !writeEnvPassed {
		return usageErr(errors.New("--write-env must be passed explicitly and cannot be inherited from a profile"))
	}
	if secretOpts.fromStdin && !cmd.Flags().Changed("secret-stdin") {
		return usageErr(errors.New("--secret-stdin must be passed explicitly and cannot be inherited from a profile"))
	}
	if secretOpts.force && !cmd.Flags().Changed("force") {
		return usageErr(errors.New("--force must be passed explicitly and cannot be inherited from a profile"))
	}
	if writeEnvPassed && strings.TrimSpace(secretOpts.writeEnv) == "" {
		return usageErr(errors.New("--write-env requires an env file path"))
	}
	if len(args) == 0 && (writeEnvPassed || secretOpts.fromStdin || secretOpts.force) {
		return usageErr(fmt.Errorf("--write-env, --force, and --secret-stdin sign forwarded events and require a local URL, for example '%s webhook listen 3001 --write-env .env'", cmd.Root().Name()))
	}
	var forward *webhookForwarder
	if len(args) == 1 {
		target, err := parseLoopbackForwardTarget(args[0])
		if err != nil {
			return usageErr(err)
		}
		forward = &webhookForwarder{target: target, timeout: webhookListenForwardTimeout, secretOpts: secretOpts}
		if cmd.Flags().Changed("timeout") {
			if flags.timeout <= 0 {
				return usageErr(errors.New("--timeout must be greater than zero"))
			}
			forward.timeout = flags.timeout
		}
	}
	if strings.TrimSpace(flags.straddleAccount) != "" {
		return usageErr(errors.New("webhook listen streams for the API key's scope and does not accept --account"))
	}
	platform, err := platformContext(cmd.Context())
	if err != nil {
		return configErr(err)
	}
	if strings.TrimSpace(platform.CurrentAccount) != "" {
		return usageErr(fmt.Errorf("webhook listen cannot run while a sticky acting account is set; clear it with '%s use-account --clear'", cmd.Root().Name()))
	}

	cfg, err := flags.loadConfig()
	if err != nil {
		return err
	}
	if err := validateWebhookListenSandbox(cfg); err != nil {
		return err
	}
	token, err := resolveWebhookListenBearer(cfg)
	if err != nil {
		return err
	}
	if u, err := url.Parse(streamURL); err != nil || !strings.EqualFold(u.Scheme, "wss") || u.Host == "" || u.User != nil || u.Opaque != "" {
		return configErr(errors.New("webhook listen stream endpoint must be a wss:// URL without userinfo"))
	}

	if forward != nil {
		if err := forward.prepareSecret(cmd.InOrStdin()); err != nil {
			return err
		}
	}
	asJSON := straddleWantsJSON(cmd, flags)
	if flags.dryRun {
		return printWebhookListenDryRun(cmd, asJSON, streamURL, forward)
	}

	streamHTTP := newWebhookStreamHTTPClient(streamTLS)
	defer streamHTTP.CloseIdleConnections()
	if forward != nil {
		forward.http = loopbackClient(forward.timeout)
		defer forward.http.CloseIdleConnections()
	}

	l := &webhookListener{
		streamURL:     streamURL,
		token:         token,
		streamHTTP:    streamHTTP,
		forward:       forward,
		out:           cmd.OutOrStdout(),
		warn:          cmd.ErrOrStderr(),
		asJSON:        asJSON,
		retryDelays:   webhookListenRetryDelays,
		reconnectWait: webhookListenReconnectDelays,
		queueCap:      maxWebhookListenQueue,
	}

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)
	return l.run(ctx)
}

func parseLoopbackForwardTarget(raw string) (webhookForwardTarget, error) {
	errNotLoopback := errors.New("the forward URL must be a loopback port or URL without userinfo, such as 3001, localhost:3001/webhooks, or http://127.0.0.1:3001/webhooks")
	postURL := raw
	if !webhookTargetSchemeRE.MatchString(raw) {
		authority, rest := raw, "/"
		if i := strings.IndexAny(raw, "/?#"); i >= 0 {
			authority, rest = raw[:i], raw[i:]
		}
		if strings.HasPrefix(authority, ":") {
			authority = "localhost" + authority
		} else if authority != "" && strings.Trim(authority, "0123456789") == "" {
			authority = "localhost:" + authority
		}
		postURL = "http://" + authority + rest
	}
	u, err := url.Parse(postURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Opaque != "" || u.Host == "" {
		return webhookForwardTarget{}, errNotLoopback
	}
	host := u.Hostname()
	if !strings.EqualFold(host, "localhost") {
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return webhookForwardTarget{}, errNotLoopback
		}
	}
	port := u.Port()
	if port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return webhookForwardTarget{}, errors.New("the forward URL has an invalid port")
		}
	} else if u.Scheme == "https" {
		port = "443"
	} else {
		port = "80"
	}
	return webhookForwardTarget{postURL: postURL, origin: u.Scheme + "://" + u.Host, hostPort: net.JoinHostPort(host, port)}, nil
}

func validateWebhookListenSandbox(cfg *config.Config) error {
	if _, conflict := cfg.EnvironmentConflict(); conflict {
		return usageErr(errors.New("webhook listen only connects to Sandbox; STRADDLE_ENVIRONMENT conflicts with STRADDLE_BASE_URL (--yes does not override this)"))
	}
	vars := cfg.EffectiveTemplateVars()
	if !strings.EqualFold(strings.TrimSpace(vars["environment"]), "sandbox") {
		return usageErr(errors.New("webhook listen only connects to Sandbox; point the CLI at Sandbox (--yes does not override this)"))
	}
	resolved := cfg.EffectiveBaseURL()
	for name, value := range vars {
		resolved = strings.ReplaceAll(resolved, "{"+name+"}", value)
	}
	u, err := url.Parse(resolved)
	if err != nil || strings.ContainsAny(resolved, "{}") ||
		!strings.EqualFold(u.Scheme, "https") ||
		!strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), "sandbox.straddle.com") ||
		u.Port() != "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return usageErr(errors.New("webhook listen only connects to https://sandbox.straddle.com and rejects custom API origins (--yes does not override this)"))
	}
	return nil
}

func resolveWebhookListenBearer(cfg *config.Config) (string, error) {
	for k := range cfg.Headers {
		if strings.EqualFold(k, straddleacct.Header) {
			return "", usageErr(errors.New("webhook listen does not accept Straddle-Account-Id in config headers"))
		}
		if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Proxy-Authorization") || strings.EqualFold(k, "Cookie") {
			return "", configErr(fmt.Errorf("webhook listen rejects extra credential header %q in config", k))
		}
	}
	header, _ := cfg.ResolveAuth()
	if header == "" {
		return "", authErr(errors.New("no Sandbox API key configured\nhint: export STRADDLE_API_KEY=<sandbox_key> or run 'straddle auth set-token --stdin'"))
	}
	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || len(token) == 0 || len(token) > 64<<10 {
		return "", authErr(errors.New("configured credential must be a single Bearer token"))
	}
	for i := range len(token) {
		if b := token[i]; b <= 0x20 || b >= 0x7f || b == ',' {
			return "", authErr(errors.New("configured credential must be a single Bearer token"))
		}
	}
	if err := config.ValidateKeyEnvironment(config.EnvSandbox, token); err != nil {
		return "", configErr(err)
	}
	return token, nil
}

func newWebhookStreamHTTPClient(tlsCfg *tls.Config) *http.Client {
	effectiveTLS := &tls.Config{MinVersion: tls.VersionTLS12}
	if tlsCfg != nil {
		effectiveTLS = tlsCfg.Clone()
		effectiveTLS.MinVersion = max(effectiveTLS.MinVersion, tls.VersionTLS12)
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			TLSClientConfig:       effectiveTLS,
			ForceAttemptHTTP2:     false,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type webhookListenEvent struct {
	raw        []byte
	webhookID  string
	eventType  string
	eventID    string
	accountID  string
	resourceID string
	status     string
	timestamp  string
	returnCode string
}

func isNonZeroUUID(s string) bool { return store.IsUUID(s) && s != zeroUUID }

func parseWebhookListenFrame(raw []byte, scope string) (webhookListenEvent, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(raw) == 0 || len(raw) > maxWebhookListenFrameBytes || len(trimmed) == 0 || trimmed[0] != '{' {
		return webhookListenEvent{}, errors.New("frame must be a bounded JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return webhookListenEvent{}, errors.New("frame is not valid JSON")
	}
	for k := range fields {
		switch k {
		case "id", "event_id", "event_type", "account_id", "data":
		default:
			return webhookListenEvent{}, errors.New("unexpected top-level field in webhook frame")
		}
	}

	var id, eventID, eventType string
	if rawID, ok := fields["id"]; !ok || json.Unmarshal(rawID, &id) != nil || !isNonZeroUUID(id) {
		return webhookListenEvent{}, errors.New("missing or invalid id GUID")
	}
	if rawEventID, ok := fields["event_id"]; !ok || json.Unmarshal(rawEventID, &eventID) != nil || !isNonZeroUUID(eventID) {
		return webhookListenEvent{}, errors.New("missing or invalid event_id GUID")
	}
	if !strings.EqualFold(id, eventID) {
		return webhookListenEvent{}, errors.New("id and event_id GUIDs do not match")
	}
	if rawType, ok := fields["event_type"]; !ok || json.Unmarshal(rawType, &eventType) != nil || !webhookEventTypeRE.MatchString(eventType) {
		return webhookListenEvent{}, errors.New("missing or invalid event_type")
	}
	var accountID string
	if rawAcct, ok := fields["account_id"]; !ok || json.Unmarshal(rawAcct, &accountID) != nil || !store.IsUUID(accountID) {
		return webhookListenEvent{}, errors.New("missing or invalid account_id GUID")
	}
	if accountID == zeroUUID {
		if scope != "platform" {
			return webhookListenEvent{}, errors.New("account-scoped webhook frame requires non-empty account_id GUID")
		}
		accountID = ""
	} else {
		accountID = strings.ToLower(accountID)
	}
	rawData, ok := fields["data"]
	if !ok || len(bytes.TrimSpace(rawData)) == 0 || bytes.TrimSpace(rawData)[0] != '{' {
		return webhookListenEvent{}, errors.New("data must be a JSON object")
	}

	var summary struct {
		ID            string `json:"id"`
		Status        string `json:"status"`
		UpdatedAt     string `json:"updated_at"`
		CreatedAt     string `json:"created_at"`
		StatusDetails struct {
			ChangedAt string `json:"changed_at"`
			Code      string `json:"code"`
		} `json:"status_details"`
	}
	_ = json.Unmarshal(rawData, &summary)

	ev := webhookListenEvent{
		raw:       raw,
		webhookID: "msg_" + strings.ToLower(eventID),
		eventType: eventType,
		eventID:   strings.ToLower(eventID),
		accountID: accountID,
	}
	if isNonZeroUUID(summary.ID) {
		ev.resourceID = strings.ToLower(summary.ID)
	}
	if webhookSafeStatusRE.MatchString(summary.Status) {
		ev.status = summary.Status
	}
	if tsRaw := cmp.Or(summary.StatusDetails.ChangedAt, summary.UpdatedAt, summary.CreatedAt); tsRaw != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, tsRaw); err == nil {
			ev.timestamp = parsed.UTC().Format(time.RFC3339)
		}
	}
	if webhookSafeReturnCodeRE.MatchString(summary.StatusDetails.Code) {
		ev.returnCode = summary.StatusDetails.Code
	}
	return ev, nil
}

type webhookListener struct {
	streamURL     string
	token         string
	streamHTTP    *http.Client
	forward       *webhookForwarder
	out           io.Writer
	warn          io.Writer
	asJSON        bool
	retryDelays   []time.Duration
	reconnectWait []time.Duration
	queueCap      int

	writeMu sync.Mutex
	enc     *json.Encoder
}

func (l *webhookListener) run(ctx context.Context) error {
	l.enc = json.NewEncoder(l.out)
	l.enc.SetEscapeHTML(false)
	if l.queueCap <= 0 {
		l.queueCap = maxWebhookListenQueue
	}

	conn, scope, _, err := l.dialStream(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}

	var localListening bool
	if f := l.forward; f != nil {
		if !f.reusedEnv {
			if err := f.secretOpts.writeEnvFile(f.rawSecret); err != nil {
				_ = conn.CloseNow()
				return err
			}
		}
		f.rawSecret = ""
		localListening = f.listening(ctx)
	}

	if err := l.emitReady(scope, localListening); err != nil {
		_ = conn.CloseNow()
		return err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	events := make(chan webhookListenEvent, l.queueCap)
	var deliverErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := l.deliverLoop(runCtx, events); err != nil {
			deliverErr = err
			cancelRun()
		}
	}()

	readErr := l.readLoop(runCtx, conn, scope, events)
	close(events)
	if readErr != nil || ctx.Err() != nil {
		cancelRun()
	}
	wg.Wait()

	if deliverErr != nil {
		return deliverErr
	}
	if readErr != nil {
		return readErr
	}
	if ctx.Err() != nil && !l.asJSON {
		l.writeWarn("Stopped.\n")
	}
	return nil
}

func (l *webhookListener) dialStream(ctx context.Context) (*websocket.Conn, string, bool, error) {
	dialCtx, cancel := context.WithTimeout(ctx, webhookListenDialTimeout)
	defer cancel()

	conn, resp, err := websocket.Dial(dialCtx, l.streamURL, &websocket.DialOptions{
		HTTPClient: l.streamHTTP,
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + l.token},
			"User-Agent":    {client.UserAgent(Version(), "webhook-listen")},
		},
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", false, ctx.Err()
		}
		if resp != nil {
			retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500
			return nil, "", retryable, handshakeStatusError(resp.StatusCode)
		}
		return nil, "", true, apiErr(errors.New("connecting to Sandbox webhook stream failed"))
	}

	scopes := resp.Header.Values("X-Straddle-Scope")
	if len(scopes) != 1 || (scopes[0] != "account" && scopes[0] != "platform") {
		_ = conn.Close(websocket.StatusProtocolError, "")
		return nil, "", false, apiErr(errors.New("stream server returned missing or invalid X-Straddle-Scope header"))
	}
	conn.SetReadLimit(maxWebhookListenFrameBytes)
	return conn, scopes[0], false, nil
}

func handshakeStatusError(status int) error {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return authErr(fmt.Errorf("Sandbox webhook stream rejected credentials (HTTP %d)\nhint: check STRADDLE_API_KEY or run 'straddle auth set-token --stdin' with a valid Sandbox API key", status))
	case status >= 300 && status <= 399:
		return apiErr(fmt.Errorf("Sandbox webhook stream returned HTTP %d redirect; refusing to follow redirects", status))
	case status == http.StatusNotFound:
		return notFoundErr(errors.New("Sandbox webhook stream endpoint not found (HTTP 404)"))
	case status == http.StatusTooManyRequests:
		return rateLimitErr(errors.New("Sandbox webhook stream rate limited (HTTP 429)"))
	default:
		return apiErr(fmt.Errorf("Sandbox webhook stream handshake failed (HTTP %d)", status))
	}
}

func (l *webhookListener) readLoop(ctx context.Context, conn *websocket.Conn, initialScope string, events chan<- webhookListenEvent) error {
	defer func() {
		if conn != nil {
			_ = conn.CloseNow()
		}
	}()

	for {
		msgType, raw, err := conn.Read(ctx)
		if err == nil {
			if msgType != websocket.MessageText {
				_ = conn.Close(websocket.StatusUnsupportedData, "")
				conn = nil
				return apiErr(errors.New("stream sent non-text WebSocket frame"))
			}
			ev, parseErr := parseWebhookListenFrame(raw, initialScope)
			if parseErr != nil {
				_ = conn.Close(websocket.StatusUnsupportedData, "")
				conn = nil
				return apiErr(fmt.Errorf("stream sent invalid webhook payload: %w", parseErr))
			}
			select {
			case events <- ev:
			default:
				_ = conn.Close(websocket.StatusTryAgainLater, "")
				conn = nil
				return fmt.Errorf("could not keep up with the stream (queue full; missed %s %s)", ev.eventType, ev.eventID)
			}
			continue
		}

		_ = conn.CloseNow()
		conn = nil
		if ctx.Err() != nil {
			return nil
		}

		status := websocket.CloseStatus(err)
		if status == websocket.StatusPolicyViolation {
			return authErr(errors.New("stream authorization denied or expired (close 1008)"))
		}
		if status == websocket.StatusMessageTooBig || strings.Contains(err.Error(), "read limited") {
			return apiErr(fmt.Errorf("stream frame exceeded %d-byte limit", maxWebhookListenFrameBytes))
		}

		reason := "connection closed"
		if status == websocket.StatusTryAgainLater {
			reason = "stream overloaded (close 1013)"
		} else if status > 0 {
			reason = fmt.Sprintf("close %d", status)
		}
		reconnected, recErr := l.reconnect(ctx, initialScope, reason)
		if recErr != nil {
			return recErr
		}
		if ctx.Err() != nil {
			if reconnected != nil {
				_ = reconnected.CloseNow()
			}
			return nil
		}
		conn = reconnected
	}
}

func (l *webhookListener) reconnect(ctx context.Context, expectedScope, reason string) (*websocket.Conn, error) {
	var lastErr error
	for i, delay := range l.reconnectWait {
		l.emitGap(reason, i+1, len(l.reconnectWait), delay)
		if !sleepCtx(ctx, delay) {
			return nil, nil
		}
		conn, scope, retryable, err := l.dialStream(ctx)
		if err == nil {
			if scope != expectedScope {
				_ = conn.Close(websocket.StatusPolicyViolation, "")
				return nil, authErr(errors.New("stream scope changed during reconnect; closing"))
			}
			if emitErr := l.emitReconnected(scope); emitErr != nil {
				_ = conn.CloseNow()
				return nil, emitErr
			}
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, nil
		}
		if !retryable {
			return nil, err
		}
		lastErr, reason = err, "reconnect failed"
	}
	return nil, apiErr(fmt.Errorf("lost connection to Sandbox webhook stream after %d reconnect attempts: %w", len(l.reconnectWait), cmp.Or(lastErr, errors.New(reason))))
}

func (l *webhookListener) deliverLoop(ctx context.Context, events <-chan webhookListenEvent) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			if err := l.deliverOne(ctx, ev); err != nil {
				return err
			}
		}
	}
}

func (l *webhookListener) deliverOne(ctx context.Context, ev webhookListenEvent) error {
	f := l.forward
	if f == nil {
		return l.emitEvent(ev, nil)
	}
	for attempt := 0; ; attempt++ {
		reqCtx, cancel := context.WithTimeout(ctx, f.timeout)
		status, err := f.post(reqCtx, ev.webhookID, ev.raw)
		cancel()
		if err == nil {
			return l.emitEvent(ev, &webhookForwardResult{httpStatus: status, delivered: true})
		}
		if ctx.Err() != nil {
			return nil
		}
		reason := safeLocalFailureReason(status, err)
		retryable := status == 0 || status == http.StatusTooManyRequests || (status >= 500 && status <= 599)
		if !retryable || attempt >= len(l.retryDelays) {
			_ = l.emitEvent(ev, &webhookForwardResult{httpStatus: status, reason: reason})
			return fmt.Errorf("local delivery failed for %s (event_id=%s) to %s: %s", ev.eventType, ev.eventID, f.target.origin, reason)
		}
		delay := l.retryDelays[attempt]
		l.writeWarn(fmt.Sprintf("warning: forward of %s (%s) to %s failed (%s); retrying in %s\n", ev.eventType, ev.eventID, f.target.origin, reason, delay))
		if !sleepCtx(ctx, delay) {
			return nil
		}
	}
}

func (f *webhookForwarder) prepareSecret(stdin io.Reader) error {
	o := f.secretOpts
	envRaw := strings.TrimSpace(os.Getenv(webhookSecretEnv))
	if o.writeEnv != "" && !o.fromStdin && !o.force {
		saved, ok, err := cliutil.ReadEnvSecret(o.writeEnv, webhookSecretEnv)
		if err != nil {
			return configErr(fmt.Errorf("--write-env: %w", err))
		}
		if ok && (envRaw == "" || envRaw == strings.TrimSpace(saved)) {
			key, err := parseWebhookSecret(saved)
			if err != nil {
				return configErr(fmt.Errorf("the signing secret in %s %w (fix it or pass --force to replace it)", o.writeEnv, err))
			}
			f.key = key
			f.reusedEnv = true
			return nil
		}
	}
	raw, key, err := o.prepare(stdin)
	if err != nil {
		return err
	}
	f.rawSecret, f.key = raw, key
	return nil
}

func (f *webhookForwarder) post(ctx context.Context, id string, body []byte) (int, error) {
	return postSignedWebhook(ctx, f.http, f.target.postURL, f.key, id, "webhook-listen", body)
}

func safeLocalFailureReason(status int, err error) string {
	switch {
	case status >= 300 && status <= 399:
		return fmt.Sprintf("HTTP %d (redirect refused)", status)
	case status != 0:
		return fmt.Sprintf("HTTP %d", status)
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case strings.Contains(err.Error(), "outside loopback"):
		return "refused outside loopback"
	default:
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return "timeout"
		}
		return "connection failed"
	}
}

func (f *webhookForwarder) listening(ctx context.Context) bool {
	tr, ok := f.http.Transport.(*http.Transport)
	if !ok || tr.DialContext == nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, webhookListenProbeTimeout)
	defer cancel()
	conn, err := tr.DialContext(probeCtx, "tcp", f.target.hostPort)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (l *webhookListener) emitReady(scope string, localListening bool) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()

	f := l.forward
	if l.asJSON {
		rec := map[string]any{
			"type":   "ready",
			"stream": map[string]any{"status": "connected", "environment": "sandbox", "scope": scope},
		}
		if f != nil {
			localStatus := "not_listening"
			if localListening {
				localStatus = "listening"
			}
			rec["local_target"] = map[string]any{"origin": f.target.origin, "host": f.target.hostPort, "status": localStatus}
			if f.secretOpts.writeEnv != "" {
				action, restart := "saved", true
				if f.reusedEnv {
					action, restart = "reused", false
				}
				rec["env_file"] = map[string]any{"path": f.secretOpts.writeEnv, "action": action, "restart_required": restart}
			}
		}
		return l.enc.Encode(rec)
	}
	if f != nil && f.secretOpts.writeEnv != "" {
		if f.reusedEnv {
			fmt.Fprintf(l.warn, "Reusing %s from %s.\n", webhookSecretEnv, f.secretOpts.writeEnv)
		} else {
			fmt.Fprintf(l.warn, "Saved %s to %s. Start or restart your app if it needs to load the new secret.\n", webhookSecretEnv, f.secretOpts.writeEnv)
		}
	}
	fmt.Fprintf(l.warn, "Stream ready: scope=%s (Sandbox live; no replay). Ctrl+C to stop.\n", scope)
	switch {
	case f == nil:
		fmt.Fprintln(l.warn, "Printing event metadata only. Pass a local URL to forward signed events to your app.")
	case localListening:
		fmt.Fprintf(l.warn, "Local port ready: %s (%s).\n", f.target.hostPort, f.target.origin)
	default:
		fmt.Fprintf(l.warn, "Local port not listening: %s (start your app at %s before creating test resources).\n", f.target.hostPort, f.target.origin)
	}
	return nil
}

type webhookForwardResult struct {
	httpStatus int
	delivered  bool
	reason     string
}

func (l *webhookListener) emitEvent(ev webhookListenEvent, delivery *webhookForwardResult) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()

	if l.asJSON {
		rec := struct {
			Type       string `json:"type"`
			EventType  string `json:"event_type"`
			EventID    string `json:"event_id"`
			AccountID  string `json:"account_id,omitempty"`
			ResourceID string `json:"resource_id,omitempty"`
			Status     string `json:"status,omitempty"`
			Timestamp  string `json:"timestamp,omitempty"`
			ReturnCode string `json:"return_code,omitempty"`
			HTTPStatus int    `json:"http_status,omitempty"`
			Delivered  *bool  `json:"delivered,omitempty"`
			Error      string `json:"error,omitempty"`
		}{Type: "event", EventType: ev.eventType, EventID: ev.eventID, AccountID: ev.accountID, ResourceID: ev.resourceID, Status: ev.status, Timestamp: ev.timestamp, ReturnCode: ev.returnCode}
		if delivery != nil {
			rec.HTTPStatus, rec.Delivered, rec.Error = delivery.httpStatus, &delivery.delivered, delivery.reason
		}
		return l.enc.Encode(rec)
	}
	var fields []string
	if ev.timestamp != "" {
		fields = append(fields, ev.timestamp)
	}
	fields = append(fields, ev.eventType, "event_id="+ev.eventID)
	for _, pair := range [][2]string{{"account=", ev.accountID}, {"id=", ev.resourceID}, {"status=", ev.status}, {"code=", ev.returnCode}} {
		if pair[1] != "" {
			fields = append(fields, pair[0]+pair[1])
		}
	}
	if delivery != nil {
		if delivery.httpStatus != 0 {
			fields = append(fields, "http="+strconv.Itoa(delivery.httpStatus))
		} else if delivery.reason != "" {
			fields = append(fields, "error="+delivery.reason)
		}
	}
	_, err := fmt.Fprintln(l.out, strings.Join(fields, "  "))
	return err
}

func (l *webhookListener) emitGap(reason string, attempt, total int, delay time.Duration) {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	fmt.Fprintf(l.warn, "warning: stream disconnected (%s); events may have been missed; reconnecting in %s (attempt %d/%d)\n", reason, delay, attempt, total)
	if l.asJSON {
		_ = l.enc.Encode(map[string]any{"type": "gap", "reason": reason, "reconnecting": true, "attempt": attempt, "retry_in_ms": delay.Milliseconds()})
	}
}

func (l *webhookListener) emitReconnected(scope string) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	if l.asJSON {
		return l.enc.Encode(map[string]any{"type": "reconnected", "stream": map[string]any{"status": "connected", "environment": "sandbox", "scope": scope}})
	}
	fmt.Fprintf(l.warn, "Stream reconnected: scope=%s (resumed live; no replay).\n", scope)
	return nil
}

func (l *webhookListener) writeWarn(msg string) {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	_, _ = io.WriteString(l.warn, msg)
}

func printWebhookListenDryRun(cmd *cobra.Command, asJSON bool, streamURL string, forward *webhookForwarder) error {
	warn := cmd.ErrOrStderr()
	fmt.Fprintf(warn, "WSS %s\n  Authorization: Bearer ****\n", streamURL)
	plan := map[string]any{"dry_run": true, "environment": "sandbox", "stream_url": streamURL}
	if forward != nil {
		fmt.Fprintf(warn, "POST %s (signed Standard Webhooks, raw payload bytes preserved)\n", forward.target.origin)
		plan["local_origin"] = forward.target.origin
		if forward.secretOpts.writeEnv != "" {
			if forward.reusedEnv {
				fmt.Fprintf(warn, "ENV %s (would reuse)\n", forward.secretOpts.writeEnv)
				plan["env_file"] = map[string]any{"path": forward.secretOpts.writeEnv, "action": "would_reuse", "restart_required": false}
			} else {
				fmt.Fprintf(warn, "ENV %s (would save)\n", forward.secretOpts.writeEnv)
				plan["env_file"] = map[string]any{"path": forward.secretOpts.writeEnv, "action": "would_save", "restart_required": true}
			}
		}
	}
	fmt.Fprintf(warn, "\n(dry run - no request sent)\n")
	if !asJSON {
		return nil
	}
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetEscapeHTML(false)
	return enc.Encode(plan)
}
