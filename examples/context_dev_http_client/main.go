package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	scrapeTool = "scrape"
	pageURL    = "https://example.com/"
)

func main() {
	if err := run(context.Background(), os.Stdin, os.Stdout, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, terminalText(err.Error()))
		os.Exit(1)
	}
}

func run(ctx context.Context, in io.Reader, out io.Writer, args []string) (err error) {
	flags := flag.NewFlagSet("context_dev_http_client", flag.ContinueOnError)
	flags.SetOutput(out)
	endpoint := flags.String("endpoint", "", "Streamable HTTP MCP endpoint (required)")
	timeout := flags.Duration("timeout", 15*time.Second, "timeout for discovery and for a tool call")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *timeout <= 0 {
		return errors.New("expected only flags and a positive timeout")
	}
	u, err := url.Parse(*endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("provide an HTTP(S) -endpoint without URL credentials")
	}

	c, err := client.NewStreamableHttpClient(u.String(), transport.WithHTTPTimeout(*timeout))
	if err != nil {
		return fmt.Errorf("create HTTP client: %w", err)
	}
	defer func() {
		if closeErr := c.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close HTTP client: %w", closeErr))
		}
	}()

	discovery, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	if err := c.Start(discovery); err != nil {
		return fmt.Errorf("start HTTP client: %w", err)
	}
	init := mcp.InitializeRequest{Params: mcp.InitializeParams{
		ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
		ClientInfo:      mcp.Implementation{Name: "context-dev-http-client", Version: "1.0.0"},
	}}
	_, err = c.Initialize(discovery, init)
	var unsupported mcp.UnsupportedProtocolVersionError
	if errors.As(err, &unsupported) {
		if version := mcp.NegotiateMutuallySupportedVersion(unsupported.Supported); version != "" && !mcp.IsModernProtocol(version) {
			init.Params.ProtocolVersion = version
			_, err = c.Initialize(discovery, init)
		}
	}
	if err != nil {
		return fmt.Errorf("initialize MCP connection: %w", err)
	}
	tools, err := c.ListTools(discovery, mcp.ListToolsRequest{})
	cancel()
	if err != nil {
		return fmt.Errorf("list tools: %w", err)
	}

	fmt.Fprintln(out, "Discovered tools:")
	found := false
	for _, tool := range tools.Tools {
		fmt.Fprintf(out, "  %q\n", tool.Name)
		found = found || tool.Name == scrapeTool
	}
	if !found {
		return errors.New(`server did not advertise "scrape"`)
	}

	fmt.Fprintf(out, "Call %s for %s as Markdown? [y/N] ", scrapeTool, pageURL)
	answer, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read confirmation: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(answer), "y") {
		fmt.Fprintln(out, "Skipped tool call.")
		return nil
	}

	call, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	result, err := c.CallTool(call, mcp.CallToolRequest{Params: mcp.CallToolParams{
		Name: scrapeTool,
		Arguments: struct {
			URL     string   `json:"url"`
			Formats []string `json:"formats"`
		}{URL: pageURL, Formats: []string{"markdown"}},
	}})
	if err != nil {
		return fmt.Errorf("call scrape: %w", err)
	}

	var texts []string
	for _, content := range result.Content {
		if text, ok := mcp.AsTextContent(content); ok && strings.TrimSpace(text.Text) != "" {
			texts = append(texts, text.Text)
		}
	}
	text := strings.Join(texts, "\n")
	if text == "" {
		if raw := strings.TrimSpace(string(result.RawStructuredContent)); raw != "null" {
			text = raw
		}
	}
	if result.IsError {
		return fmt.Errorf("scrape reported a tool error: %q", text)
	}
	if text == "" {
		return errors.New("scrape returned no text or structured content")
	}
	fmt.Fprintln(out, terminalText(text))
	return nil
}

func terminalText(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, text)
}
