package uiclient

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"teda/internal/uiprotocol"
)

type ProjectWebClient struct{ client *Client }

var errWebProjectBinding = errors.New("project web connection could not be authenticated")

// BindProjectWeb returns a client that authenticates each new TCP connection to the pinned project backend.
func (c *Client) BindProjectWeb(workspaceID string) (*ProjectWebClient, error) {
	if c == nil || c.instanceID == "" || workspaceID == "" {
		return nil, invalidConfig("多工程网页必须固定后台实例和工作空间")
	}
	base, err := c.webBaseURL()
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() != "127.0.0.1" {
		return nil, invalidConfig("多工程网页后台必须使用 127.0.0.1")
	}
	bound := *c
	bound.http = newHTTPClient(c.timeout)
	transport := bound.http.Transport.(*http.Transport)
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != u.Host {
			return nil, errWebProjectBinding
		}
		conn, err := (&net.Dialer{Timeout: connectTimeout}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		var raw [32]byte
		_, _ = rand.Read(raw[:])
		nonce := base64.RawURLEncoding.EncodeToString(raw[:])
		connect := uiprotocol.ProjectWebProof(c.token, "connect", nonce, c.instanceID, workspaceID)
		accept := uiprotocol.ProjectWebProof(c.token, "accept", nonce, c.instanceID, workspaceID)
		if err := proveWebConnection(conn, base, nonce, connect, accept); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}
	return &ProjectWebClient{client: &bound}, nil
}

func proveWebConnection(conn net.Conn, base, nonce, connect, accept string) error {
	if err := conn.SetDeadline(time.Now().Add(connectTimeout)); err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodHead, base+uiprotocol.ProjectWebBindingPath, nil)
	if err != nil {
		return err
	}
	req.Header.Set(uiprotocol.ProjectWebNonceHeader, nonce)
	req.Header.Set(uiprotocol.ProjectWebProofHeader, connect)
	if err := req.Write(conn); err != nil {
		return err
	}
	reader := bufio.NewReader(io.LimitReader(conn, 16<<10))
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		return errWebProjectBinding
	}
	_ = resp.Body.Close()
	proofs := resp.Header.Values(uiprotocol.ProjectWebProofHeader)
	if resp.StatusCode != http.StatusNoContent || resp.Close || reader.Buffered() != 0 ||
		len(proofs) != 1 || subtle.ConstantTimeCompare([]byte(proofs[0]), []byte(accept)) != 1 {
		return errWebProjectBinding
	}
	return conn.SetDeadline(time.Time{})
}

// CloseIdleProjectWebConnections releases inactive connections at hub shutdown.
func (c *ProjectWebClient) CloseIdleProjectWebConnections() { c.client.http.CloseIdleConnections() }

// ProjectWebRequest uses the same authenticated transport as project session creation.
func (c *ProjectWebClient) ProjectWebRequest(r *http.Request) (*http.Response, error) {
	return c.client.http.Do(r)
}

// BoardApply sends a scoped board command over the authenticated project transport.
func (c *ProjectWebClient) BoardGet(ctx context.Context, args uiprotocol.BoardGetArgs) (uiprotocol.BoardOut, error) {
	return c.client.BoardGet(ctx, args)
}

func (c *ProjectWebClient) BoardApply(ctx context.Context, args uiprotocol.BoardApplyArgs) (uiprotocol.BoardOut, error) {
	return c.client.BoardApply(ctx, args)
}

func (c *ProjectWebClient) CheckWebStatic(ctx context.Context) (WebStaticStatus, error) {
	return c.client.CheckWebStatic(ctx)
}

func (c *ProjectWebClient) ContainsToken(text string) bool {
	return c.client.ContainsToken(text)
}

func (c *ProjectWebClient) CreateProjectWebSession(ctx context.Context) (NativeWebSession, *http.Cookie, error) {
	return c.client.createNativeWebSession(ctx, true)
}

// CreateSwitchableProjectWebSession permits the ordinary project's host to hand off this session.
func (c *ProjectWebClient) CreateSwitchableProjectWebSession(ctx context.Context) (NativeWebSession, *http.Cookie, error) {
	return c.client.createNativeWebSession(ctx, false)
}
