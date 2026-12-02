// Package proxmox is the minimal Proxmox VE API client gpu-power needs: read
// a VM's status, start it, and ask it to shut down cleanly.
//
// It deliberately has no stop, reset or forceStop call. The token it runs with
// has VM.PowerMgmt, which would allow them, so the only guarantee that the
// controller never hard-stops the VM is that this package cannot express it.
package proxmox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// VMStatus is the "status" field of status/current: "running" or "stopped".
// Proxmox also reports "paused" through qmpstatus, which is not modelled here:
// a paused VM is "running" as far as power goes.
type VMStatus string

const (
	StatusRunning VMStatus = "running"
	StatusStopped VMStatus = "stopped"
)

// API is what the controller uses. An interface so tests can fake it.
type API interface {
	Status(ctx context.Context) (VMStatus, error)
	Start(ctx context.Context) error
	Shutdown(ctx context.Context, timeout time.Duration) error
}

// Client talks to one VM on one Proxmox node.
type Client struct {
	baseURL string // https://host:8006, no trailing slash
	node    string
	vmid    int
	auth    string // the full Authorization header value
	http    *http.Client
}

// New returns a client for VM vmid on Proxmox node pveNode.
//
// TLS uses Go's default verification against the system CA bundle. There is
// intentionally no option to skip it: the API is served with a publicly
// trusted certificate on its own domain.
func New(baseURL, pveNode string, vmid int, tokenID, tokenSecret string) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("parse Proxmox URL: %w", err)
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("Proxmox URL must be https, got %q", u.Scheme)
	}
	if pveNode == "" || vmid <= 0 {
		return nil, errors.New("Proxmox node name and a positive VM ID are required")
	}
	if tokenID == "" || tokenSecret == "" {
		return nil, errors.New("Proxmox token ID and secret are required")
	}
	if !strings.Contains(tokenID, "!") {
		return nil, fmt.Errorf("token ID %q should look like user@realm!name", tokenID)
	}
	return &Client{
		baseURL: strings.TrimRight(u.String(), "/"),
		node:    pveNode,
		vmid:    vmid,
		auth:    "PVEAPIToken=" + tokenID + "=" + tokenSecret,
		http:    &http.Client{Timeout: 30 * time.Second},
	}, nil
}

func (c *Client) vmPath(suffix string) string {
	return fmt.Sprintf("%s/api2/json/nodes/%s/qemu/%d/%s",
		c.baseURL, url.PathEscape(c.node), c.vmid, suffix)
}

// Status returns the VM's power state.
func (c *Client) Status(ctx context.Context) (VMStatus, error) {
	var out struct {
		Data struct {
			Status VMStatus `json:"status"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, c.vmPath("status/current"), nil, &out); err != nil {
		return "", err
	}
	switch out.Data.Status {
	case StatusRunning, StatusStopped:
		return out.Data.Status, nil
	default:
		return "", fmt.Errorf("unexpected VM status %q", out.Data.Status)
	}
}

// Start powers the VM on. Proxmox runs it as a task and returns at once.
func (c *Client) Start(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, c.vmPath("status/start"), url.Values{}, nil)
}

// Shutdown asks the guest to shut down (ACPI, or the guest agent), giving it
// timeout to finish. forceStop is never sent, so if the guest does not stop
// in time, Proxmox gives up and the VM stays running.
func (c *Client) Shutdown(ctx context.Context, timeout time.Duration) error {
	form := url.Values{}
	form.Set("timeout", strconv.Itoa(int(timeout.Seconds())))
	return c.do(ctx, http.MethodPost, c.vmPath("status/shutdown"), form, nil)
}

// do sends one request. The token is never included in returned errors.
func (c *Client) do(ctx context.Context, method, target string, form url.Values, out any) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", c.auth)
	req.Header.Set("Accept", "application/json")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, redact(target), err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%s %s: read body: %w", method, redact(target), err)
	}
	if resp.StatusCode/100 != 2 {
		// Proxmox puts the reason in the status line ("401 permission
		// denied - invalid PVE ticket"), and sometimes in the body.
		return &HTTPError{Method: method, Path: redact(target), Status: resp.Status, Body: strings.TrimSpace(string(raw))}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s %s: decode: %w", method, redact(target), err)
	}
	return nil
}

// redact keeps only the path, so logs carry no host:port.
func redact(target string) string {
	if u, err := url.Parse(target); err == nil {
		return u.Path
	}
	return "<url>"
}

// HTTPError is a non-2xx answer from the API.
type HTTPError struct {
	Method, Path, Status, Body string
}

func (e *HTTPError) Error() string {
	msg := fmt.Sprintf("%s %s: %s", e.Method, e.Path, e.Status)
	if e.Body != "" && len(e.Body) < 300 {
		msg += ": " + e.Body
	}
	return msg
}
