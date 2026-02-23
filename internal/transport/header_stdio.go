package transport

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// HeaderStdioTransport implements MCP transport over stdin/stdout using
// Content-Length framed JSON-RPC messages.
type HeaderStdioTransport struct{}

func (*HeaderStdioTransport) Connect(context.Context) (mcp.Connection, error) {
	return &headerConn{
		reader: bufio.NewReader(os.Stdin),
		writer: os.Stdout,
	}, nil
}

type headerConn struct {
	reader *bufio.Reader
	writer io.Writer
	mu     sync.Mutex
}

func (c *headerConn) Read(context.Context) (jsonrpc.Message, error) {
	contentLength := -1

	for {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}

		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(name), "Content-Length") {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				return nil, fmt.Errorf("invalid Content-Length header: %w", err)
			}
			contentLength = n
		}
	}

	if contentLength < 0 {
		return nil, fmt.Errorf("missing Content-Length header")
	}

	payload := make([]byte, contentLength)
	if _, err := io.ReadFull(c.reader, payload); err != nil {
		return nil, err
	}

	return jsonrpc.DecodeMessage(payload)
}

func (c *headerConn) Write(_ context.Context, msg jsonrpc.Message) error {
	body, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return err
	}
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body))

	c.mu.Lock()
	defer c.mu.Unlock()

	if _, err := io.WriteString(c.writer, header); err != nil {
		return err
	}
	_, err = c.writer.Write(body)
	return err
}

func (*headerConn) Close() error {
	return nil
}

func (*headerConn) SessionID() string {
	return ""
}
