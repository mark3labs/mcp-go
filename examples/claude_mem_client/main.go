package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	claudeMemRemoteURL = "https://cmem.ai/api/mcp"
	defaultRedirectURI = "http://127.0.0.1:8085/oauth/callback"
	oauthTimeout       = 2 * time.Minute
	callTimeout        = 30 * time.Second
)

type runConfig struct {
	mode         string
	query        string
	redirectURI  string
	remoteURL    string
	stdioCommand string
	stdioEnv     []string
	stdioArgs    []string
	openBrowser  func(string)
	oauthTimeout time.Duration
	callTimeout  time.Duration
	out          io.Writer
}

func main() {
	mode := flag.String("mode", "stdio", "Transport mode: stdio or oauth")
	query := flag.String("query", "", "Optional search query to run against Claude-Mem")
	redirectURI := flag.String("redirect-uri", defaultRedirectURI, "Local HTTP loopback IP OAuth callback URL with explicit port for oauth mode")
	flag.Parse()

	if err := run(context.Background(), runConfig{
		mode:        *mode,
		query:       *query,
		redirectURI: *redirectURI,
	}); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, cfg runConfig) error {
	if cfg.remoteURL == "" {
		cfg.remoteURL = claudeMemRemoteURL
	}
	if cfg.stdioCommand == "" {
		cfg.stdioCommand = "npx"
		cfg.stdioArgs = []string{"-y", "claude-mem@17.18.1", "mcp"}
	}
	if cfg.openBrowser == nil {
		cfg.openBrowser = openBrowser
	}
	if cfg.oauthTimeout <= 0 {
		cfg.oauthTimeout = oauthTimeout
	}
	if cfg.callTimeout <= 0 {
		cfg.callTimeout = callTimeout
	}
	if cfg.out == nil {
		cfg.out = os.Stdout
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var (
		c   *client.Client
		err error
	)

	switch cfg.mode {
	case "stdio":
		c, err = client.NewStdioMCPClient(cfg.stdioCommand, cfg.stdioEnv, cfg.stdioArgs...)
		if err != nil {
			return fmt.Errorf("failed to create stdio client: %w", err)
		}
	case "oauth":
		if _, err := validateLoopbackRedirectURI(cfg.redirectURI); err != nil {
			return err
		}
		oauthConfig := client.OAuthConfig{
			RedirectURI: cfg.redirectURI,
			Scopes:      []string{"read:memory"},
			TokenStore:  client.NewMemoryTokenStore(),
			PKCEEnabled: true,
		}
		c, err = client.NewOAuthStreamableHttpClient(cfg.remoteURL, oauthConfig)
		if err != nil {
			return fmt.Errorf("failed to create OAuth client: %w", err)
		}
	default:
		return fmt.Errorf("unsupported mode %q: expected stdio or oauth", cfg.mode)
	}
	defer c.Close()

	if err := c.Start(runCtx); err != nil {
		if !client.IsOAuthAuthorizationRequiredError(err) {
			return fmt.Errorf("failed to start client: %w", err)
		}
		if err := authorizeOAuth(runCtx, err, cfg.redirectURI, cfg.oauthTimeout, cfg.openBrowser, cfg.out); err != nil {
			return err
		}
		if err := c.Start(runCtx); err != nil {
			return fmt.Errorf("failed to start client after authorization: %w", err)
		}
	}

	initReq := mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			ClientInfo: mcp.Implementation{
				Name:    "mcp-go-claude-mem-example",
				Version: "1.0.0",
			},
		},
	}

	initResult, err := callWithTimeout(runCtx, cfg.callTimeout, func(callCtx context.Context) (*mcp.InitializeResult, error) {
		return c.Initialize(callCtx, initReq)
	})
	if err != nil {
		if !client.IsOAuthAuthorizationRequiredError(err) {
			return fmt.Errorf("failed to initialize client: %w", err)
		}
		if err := authorizeOAuth(runCtx, err, cfg.redirectURI, cfg.oauthTimeout, cfg.openBrowser, cfg.out); err != nil {
			return err
		}
		initResult, err = callWithTimeout(runCtx, cfg.callTimeout, func(callCtx context.Context) (*mcp.InitializeResult, error) {
			return c.Initialize(callCtx, initReq)
		})
		if err != nil {
			return fmt.Errorf("failed to initialize client after authorization: %w", err)
		}
	}

	fmt.Fprintf(cfg.out, "Connected to %s %s\n", initResult.ServerInfo.Name, initResult.ServerInfo.Version)

	toolsResult, err := callWithTimeout(runCtx, cfg.callTimeout, func(callCtx context.Context) (*mcp.ListToolsResult, error) {
		return c.ListTools(callCtx, mcp.ListToolsRequest{})
	})
	if err != nil {
		return fmt.Errorf("failed to list tools: %w", err)
	}

	fmt.Fprintf(cfg.out, "Available tools (%d):\n", len(toolsResult.Tools))
	for _, tool := range toolsResult.Tools {
		fmt.Fprintf(cfg.out, "- %s: %s\n", tool.Name, tool.Description)
	}

	if cfg.query == "" {
		return nil
	}

	callReq := mcp.CallToolRequest{}
	callReq.Params.Name = "search"
	callReq.Params.Arguments = map[string]any{
		"query": cfg.query,
		"limit": 5,
	}

	callResult, err := callWithTimeout(runCtx, cfg.callTimeout, func(callCtx context.Context) (*mcp.CallToolResult, error) {
		return c.CallTool(callCtx, callReq)
	})
	if err != nil {
		return fmt.Errorf("failed to call search tool: %w", err)
	}
	if callResult.IsError {
		var diag strings.Builder
		for _, content := range callResult.Content {
			if textContent, ok := content.(mcp.TextContent); ok && textContent.Text != "" {
				if diag.Len() > 0 {
					diag.WriteString("; ")
				}
				diag.WriteString(textContent.Text)
			}
		}
		if diag.Len() == 0 {
			return errors.New("search tool returned an error")
		}
		return fmt.Errorf("search tool returned an error: %s", diag.String())
	}

	fmt.Fprintln(cfg.out, "\nSearch results:")
	for _, content := range callResult.Content {
		if textContent, ok := content.(mcp.TextContent); ok {
			fmt.Fprintln(cfg.out, textContent.Text)
		}
	}

	return nil
}

func callWithTimeout[T any](parent context.Context, timeout time.Duration, fn func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	return fn(ctx)
}

type oauthCallbackRequest struct {
	params   url.Values
	resultCh chan error
}

func authorizeOAuth(parentCtx context.Context, authErr error, redirectURI string, timeout time.Duration, launchBrowser func(string), out io.Writer) error {
	if timeout <= 0 {
		timeout = oauthTimeout
	}
	if launchBrowser == nil {
		launchBrowser = openBrowser
	}
	if out == nil {
		out = os.Stdout
	}

	authCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	redirectURL, err := validateLoopbackRedirectURI(redirectURI)
	if err != nil {
		return err
	}

	oauthHandler := client.GetOAuthHandler(authErr)
	if oauthHandler == nil {
		return errors.New("missing OAuth handler in authorization error")
	}

	callbackPath := redirectURL.Path
	if callbackPath == "" {
		callbackPath = "/"
	}

	codeVerifier, err := client.GenerateCodeVerifier()
	if err != nil {
		return fmt.Errorf("failed to generate PKCE code verifier: %w", err)
	}
	codeChallenge := client.GenerateCodeChallenge(codeVerifier)

	state, err := client.GenerateState()
	if err != nil {
		return fmt.Errorf("failed to generate OAuth state: %w", err)
	}

	callbackChan := make(chan oauthCallbackRequest, 1)
	abortedCh := make(chan struct{})
	var sendOnce sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc(callbackPath, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		states := query["state"]
		if len(states) != 1 || states[0] != state {
			http.Error(w, "Invalid or missing OAuth state", http.StatusBadRequest)
			return
		}

		var resultCh chan error
		sendOnce.Do(func() {
			resultCh = make(chan error, 1)
			callbackChan <- oauthCallbackRequest{
				params:   query,
				resultCh: resultCh,
			}
		})
		if resultCh == nil {
			http.Error(w, "OAuth callback already processed", http.StatusConflict)
			return
		}

		var cbErr error
		select {
		case cbErr = <-resultCh:
		case <-abortedCh:
			http.Error(w, "Authorization timed out", http.StatusRequestTimeout)
			return
		case <-r.Context().Done():
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if cbErr != nil {
			w.WriteHeader(http.StatusBadRequest)
			if _, writeErr := w.Write([]byte("<html><body><h1>Authorization Failed</h1><p>Authorization was denied or could not be completed. Return to the terminal for details.</p></body></html>")); writeErr != nil {
				log.Printf("Error writing OAuth failure response: %v", writeErr)
			}
			return
		}
		if _, writeErr := w.Write([]byte("<html><body><h1>Authorization Successful</h1><p>You can close this window.</p></body></html>")); writeErr != nil {
			log.Printf("Error writing OAuth callback response: %v", writeErr)
		}
	})

	lc := net.ListenConfig{}
	ln, err := lc.Listen(authCtx, "tcp", redirectURL.Host)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", redirectURL.Host, err)
	}
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	defer server.Close()
	accepted := false
	defer func() {
		if !accepted {
			close(abortedCh)
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer shutdownCancel()
			if shutdownErr := server.Shutdown(shutdownCtx); shutdownErr != nil && !errors.Is(shutdownErr, http.ErrServerClosed) {
				log.Printf("Error shutting down OAuth callback server: %v", shutdownErr)
			}
		}
	}()

	go func() {
		if serveErr := server.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			log.Printf("OAuth callback server error: %v", serveErr)
		}
	}()

	if oauthHandler.GetClientID() == "" {
		if err := oauthHandler.RegisterClient(authCtx, "mcp-go-claude-mem-example"); err != nil {
			return fmt.Errorf("failed to register OAuth client: %w", err)
		}
	}

	authURL, err := oauthHandler.GetAuthorizationURL(authCtx, state, codeChallenge)
	if err != nil {
		return fmt.Errorf("failed to get authorization URL: %w", err)
	}

	fmt.Fprintf(out, "Open the following URL to authorize Claude-Mem:\n%s\n", authURL)
	launchBrowser(authURL)

	var req oauthCallbackRequest
	select {
	case req = <-callbackChan:
		accepted = true
	case <-authCtx.Done():
		return fmt.Errorf("timed out waiting for OAuth callback: %w", authCtx.Err())
	}

	cbErr := oauthHandler.ProcessAuthorizationCallback(authCtx, req.params, codeVerifier)
	req.resultCh <- cbErr

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer shutdownCancel()
	if shutdownErr := server.Shutdown(shutdownCtx); shutdownErr != nil {
		log.Printf("Error shutting down OAuth callback server: %v", shutdownErr)
	}

	if cbErr != nil {
		return fmt.Errorf("failed to complete OAuth callback: %w", cbErr)
	}

	return nil
}

func validateLoopbackRedirectURI(rawURI string) (*url.URL, error) {
	if rawURI == "" || strings.IndexFunc(rawURI, unicode.IsSpace) != -1 {
		return nil, fmt.Errorf("invalid redirect URI %q: must be an HTTP loopback IP literal with an explicit port", rawURI)
	}

	u, err := url.Parse(rawURI)
	if err != nil {
		return nil, fmt.Errorf("invalid redirect URI %q: %w", rawURI, err)
	}
	if u.Scheme != "http" {
		return nil, fmt.Errorf("invalid redirect URI %q: scheme must be http", rawURI)
	}
	if u.Opaque != "" || u.Host == "" {
		return nil, fmt.Errorf("invalid redirect URI %q: host and explicit port are required", rawURI)
	}
	if u.User != nil {
		return nil, fmt.Errorf("invalid redirect URI %q: userinfo is not allowed", rawURI)
	}
	if u.RawQuery != "" || u.ForceQuery {
		return nil, fmt.Errorf("invalid redirect URI %q: query string is not allowed", rawURI)
	}
	if u.Fragment != "" || strings.Contains(rawURI, "#") {
		return nil, fmt.Errorf("invalid redirect URI %q: fragment is not allowed", rawURI)
	}

	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil || host == "" || portStr == "" {
		return nil, fmt.Errorf("invalid redirect URI %q: must include a loopback IP literal and explicit port", rawURI)
	}

	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Zone() != "" || addr.Is4In6() || !addr.IsLoopback() {
		return nil, fmt.Errorf("invalid redirect URI %q: host %q must be a loopback IP literal (such as 127.0.0.1 or [::1])", rawURI, host)
	}
	if addr.Is4() && strings.HasPrefix(u.Host, "[") {
		return nil, fmt.Errorf("invalid redirect URI %q: IPv4 loopback address must not be bracketed", rawURI)
	}

	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port == 0 || strconv.FormatUint(port, 10) != portStr {
		return nil, fmt.Errorf("invalid redirect URI %q: port %q must be a valid explicit TCP port (1-65535)", rawURI, portStr)
	}

	return u, nil
}

func openBrowser(targetURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "linux":
		cmd = exec.Command("xdg-open", targetURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	case "darwin":
		cmd = exec.Command("open", targetURL)
	default:
		return
	}

	if err := cmd.Start(); err != nil {
		log.Printf("Failed to open browser automatically: %v", err)
	}
}
