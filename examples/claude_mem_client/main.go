package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	claudeMemRemoteURL = "https://cmem.ai/api/mcp"
	defaultRedirectURI = "http://127.0.0.1:8085/oauth/callback"
	defaultTimeout     = 2 * time.Minute
)

func main() {
	mode := flag.String("mode", "stdio", "Transport mode: stdio or oauth")
	query := flag.String("query", "", "Optional search query to run against Claude-Mem")
	redirectURI := flag.String("redirect-uri", defaultRedirectURI, "OAuth callback URL for oauth mode")
	flag.Parse()

	if err := run(*mode, *query, *redirectURI); err != nil {
		log.Fatal(err)
	}
}

func run(mode, query, redirectURI string) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	var (
		c   *client.Client
		err error
	)

	switch mode {
	case "stdio":
		c, err = client.NewStdioMCPClient("npx", nil, "-y", "claude-mem@17.18.1", "mcp")
		if err != nil {
			return fmt.Errorf("failed to create stdio client: %w", err)
		}
	case "oauth":
		oauthConfig := client.OAuthConfig{
			RedirectURI: redirectURI,
			Scopes:      []string{"read:memory", "write:memory"},
			TokenStore:  client.NewMemoryTokenStore(),
			PKCEEnabled: true,
		}
		c, err = client.NewOAuthStreamableHttpClient(claudeMemRemoteURL, oauthConfig)
		if err != nil {
			return fmt.Errorf("failed to create OAuth client: %w", err)
		}
	default:
		return fmt.Errorf("unsupported mode %q: expected stdio or oauth", mode)
	}
	defer c.Close()

	if err := c.Start(ctx); err != nil {
		if !client.IsOAuthAuthorizationRequiredError(err) {
			return fmt.Errorf("failed to start client: %w", err)
		}
		if err := authorizeOAuth(ctx, err, redirectURI); err != nil {
			return err
		}
		if err := c.Start(ctx); err != nil {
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

	initResult, err := c.Initialize(ctx, initReq)
	if err != nil {
		if !client.IsOAuthAuthorizationRequiredError(err) {
			return fmt.Errorf("failed to initialize client: %w", err)
		}
		if err := authorizeOAuth(ctx, err, redirectURI); err != nil {
			return err
		}
		initResult, err = c.Initialize(ctx, initReq)
		if err != nil {
			return fmt.Errorf("failed to initialize client after authorization: %w", err)
		}
	}

	fmt.Printf("Connected to %s %s\n", initResult.ServerInfo.Name, initResult.ServerInfo.Version)

	toolsResult, err := c.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		return fmt.Errorf("failed to list tools: %w", err)
	}

	fmt.Printf("Available tools (%d):\n", len(toolsResult.Tools))
	for _, tool := range toolsResult.Tools {
		fmt.Printf("- %s: %s\n", tool.Name, tool.Description)
	}

	if query == "" {
		return nil
	}

	callReq := mcp.CallToolRequest{}
	callReq.Params.Name = "search"
	callReq.Params.Arguments = map[string]any{
		"query": query,
		"limit": 5,
	}

	callResult, err := c.CallTool(ctx, callReq)
	if err != nil {
		return fmt.Errorf("failed to call search tool: %w", err)
	}

	fmt.Println("\nSearch results:")
	for _, content := range callResult.Content {
		if textContent, ok := content.(mcp.TextContent); ok {
			fmt.Println(textContent.Text)
		}
	}

	return nil
}

func authorizeOAuth(ctx context.Context, authErr error, redirectURI string) error {
	oauthHandler := client.GetOAuthHandler(authErr)
	if oauthHandler == nil {
		return errors.New("missing OAuth handler in authorization error")
	}

	redirectURL, err := url.Parse(redirectURI)
	if err != nil {
		return fmt.Errorf("invalid redirect URI: %w", err)
	}
	callbackPath := redirectURL.Path
	if callbackPath == "" {
		callbackPath = "/"
	}

	callbackChan := make(chan url.Values, 1)
	var sendOnce sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc(callbackPath, func(w http.ResponseWriter, r *http.Request) {
		sendOnce.Do(func() {
			callbackChan <- r.URL.Query()
		})
		w.Header().Set("Content-Type", "text/html")
		if _, writeErr := w.Write([]byte("<html><body><h1>Authorization Successful</h1><p>You can close this window.</p></body></html>")); writeErr != nil {
			log.Printf("Error writing OAuth callback response: %v", writeErr)
		}
	})

	lc := net.ListenConfig{}
	ln, err := lc.Listen(ctx, "tcp", redirectURL.Host)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", redirectURL.Host, err)
	}
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	defer server.Close()

	go func() {
		if serveErr := server.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			log.Printf("OAuth callback server error: %v", serveErr)
		}
	}()

	codeVerifier, err := client.GenerateCodeVerifier()
	if err != nil {
		return fmt.Errorf("failed to generate PKCE code verifier: %w", err)
	}
	codeChallenge := client.GenerateCodeChallenge(codeVerifier)

	state, err := client.GenerateState()
	if err != nil {
		return fmt.Errorf("failed to generate OAuth state: %w", err)
	}

	if oauthHandler.GetClientID() == "" {
		if err := oauthHandler.RegisterClient(ctx, "mcp-go-claude-mem-example"); err != nil {
			return fmt.Errorf("failed to register OAuth client: %w", err)
		}
	}

	authURL, err := oauthHandler.GetAuthorizationURL(ctx, state, codeChallenge)
	if err != nil {
		return fmt.Errorf("failed to get authorization URL: %w", err)
	}

	fmt.Printf("Open the following URL to authorize Claude-Mem:\n%s\n", authURL)
	openBrowser(authURL)

	var params url.Values
	select {
	case params = <-callbackChan:
	case <-ctx.Done():
		return fmt.Errorf("timed out waiting for OAuth callback: %w", ctx.Err())
	}

	if err := oauthHandler.ProcessAuthorizationCallback(ctx, params, codeVerifier); err != nil {
		return fmt.Errorf("failed to complete OAuth callback: %w", err)
	}

	return nil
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
