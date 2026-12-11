package vless

import (
	"context"
	"fmt"
	"net"
)

// Client представляет клиент VLESS поверх Reality.
type Client struct {
	uuid [16]byte
	cfg  *RealityConfig
}

// NewClient создаёт новый экземпляр клиента VLESS.
func NewClient(uuid [16]byte, cfg *RealityConfig) *Client {
	return &Client{
		uuid: uuid,
		cfg:  cfg,
	}
}

// NewChainedClient создаёт VLESS-клиент, туннелируемый поверх предыдущего звена цепочки (upstream -> this -> target).
// Гарантирует строгий режим fail-closed (принцип Unbihex 0.2.16): при отказе upstream соединение
// прерывается с ошибкой и никогда не откатывается на прямой WAN.
func NewChainedClient(upstream *Client, uuid [16]byte, cfg *RealityConfig) (*Client, error) {
	if upstream == nil {
		return nil, fmt.Errorf("chain fail-closed: upstream client is nil")
	}
	if cfg == nil {
		return nil, fmt.Errorf("chain fail-closed: reality config is nil")
	}
	cloned := *cfg
	cloned.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" && network != "tcp4" && network != "tcp6" {
			return nil, fmt.Errorf("chain fail-closed: unsupported network %q", network)
		}
		return upstream.DialTCP(ctx, addr)
	}
	return &Client{
		uuid: uuid,
		cfg:  &cloned,
	}, nil
}

// DialTCP устанавливает защищённое соединение через VLESS Reality с поддержкой flow="xtls-rprx-vision".
func (c *Client) DialTCP(ctx context.Context, target string) (net.Conn, error) {
	conn, err := Dial(ctx, c.cfg)
	if err != nil {
		return nil, fmt.Errorf("reality dial: %w", err)
	}

	req := &Request{
		UUID:   c.uuid,
		Cmd:    CmdTCP,
		Target: target,
		Flow:   AddonFlowVision,
	}

	hdr, err := req.Encode()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("encode vless header: %w", err)
	}

	return NewVisionConn(conn, hdr, c.uuid), nil
}

// DialUDP устанавливает VLESS-туннель для передачи UDP трафика.
func (c *Client) DialUDP(ctx context.Context, target string) (net.Conn, error) {
	conn, err := Dial(ctx, c.cfg)
	if err != nil {
		return nil, fmt.Errorf("reality dial: %w", err)
	}

	req := &Request{
		UUID:   c.uuid,
		Cmd:    CmdUDP,
		Target: target,
		Flow:   "",
	}

	hdr, err := req.Encode()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("encode vless header: %w", err)
	}

	return NewVisionConn(conn, hdr, c.uuid), nil
}

// DialXHTTPWithCDN устанавливает VLESS-соединение через XHTTP поверх Reality с поддержкой CDN фронтинга.
func (c *Client) DialXHTTPWithCDN(ctx context.Context, target string, path string, mode string, cdnHost string) (net.Conn, error) {
	cfg := &XHTTPConfig{
		Reality: c.cfg,
		Path:    path,
		Mode:    mode,
		CDNHost: cdnHost,
	}
	return DialXHTTP(ctx, c.uuid, target, cfg)
}

// DialXHTTP устанавливает VLESS-соединение через XHTTP поверх Reality.
func (c *Client) DialXHTTP(ctx context.Context, target string, path string, mode string) (net.Conn, error) {
	return c.DialXHTTPWithCDN(ctx, target, path, mode, "")
}
