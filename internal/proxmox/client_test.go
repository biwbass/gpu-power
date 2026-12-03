package proxmox

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type recorded struct {
	method, path, auth, body string
}

func fakePVE(t *testing.T, status string, code int) (*Client, *[]recorded) {
	t.Helper()
	var mu sync.Mutex
	var reqs []recorded
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, recorded{r.Method, r.URL.Path, r.Header.Get("Authorization"), string(b)})
		mu.Unlock()
		if code != http.StatusOK {
			http.Error(w, "nope", code)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/status/current") {
			_, _ = io.WriteString(w, `{"data":{"status":"`+status+`","qmpstatus":"`+status+`"}}`)
			return
		}
		// The qemu list gives vmid as a number, the lxc list as a string.
		if strings.HasSuffix(r.URL.Path, "/nodes/pve/qemu") {
			_, _ = io.WriteString(w, `{"data":[{"vmid":201,"status":"stopped"},{"vmid":105,"status":"running"}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/nodes/pve/lxc") {
			_, _ = io.WriteString(w, `{"data":[{"vmid":"300","status":"stopped"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":"UPID:pve:0001:task"}`)
	}))
	t.Cleanup(srv.Close)

	c, err := New(srv.URL, "pve", 201, "gpu-power@pve!controller", "s3cr3t")
	if err != nil {
		t.Fatal(err)
	}
	// The test server's certificate is self-signed; trust it here only.
	c.http = srv.Client()
	return c, &reqs
}

func TestStatus(t *testing.T) {
	for _, s := range []VMStatus{StatusRunning, StatusStopped} {
		c, reqs := fakePVE(t, string(s), http.StatusOK)
		got, err := c.Status(context.Background())
		if err != nil || got != s {
			t.Fatalf("Status() = %q, %v; want %q", got, err, s)
		}
		r := (*reqs)[0]
		if r.method != http.MethodGet || r.path != "/api2/json/nodes/pve/qemu/201/status/current" {
			t.Errorf("request = %s %s", r.method, r.path)
		}
		if r.auth != "PVEAPIToken=gpu-power@pve!controller=s3cr3t" {
			t.Errorf("auth header = %q", r.auth)
		}
	}
}

func TestStatusRejectsUnknown(t *testing.T) {
	c, _ := fakePVE(t, "prelaunch", http.StatusOK)
	if _, err := c.Status(context.Background()); err == nil {
		t.Fatal("want an error for an unknown status")
	}
}

func TestStartAndShutdown(t *testing.T) {
	c, reqs := fakePVE(t, "running", http.StatusOK)
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Shutdown(context.Background(), 180*time.Second); err != nil {
		t.Fatal(err)
	}
	if (*reqs)[0].path != "/api2/json/nodes/pve/qemu/201/status/start" || (*reqs)[0].method != http.MethodPost {
		t.Errorf("start request = %+v", (*reqs)[0])
	}
	sd := (*reqs)[1]
	if sd.path != "/api2/json/nodes/pve/qemu/201/status/shutdown" || sd.method != http.MethodPost {
		t.Errorf("shutdown request = %+v", sd)
	}
	form, _ := url.ParseQuery(sd.body)
	if form.Get("timeout") != "180" {
		t.Errorf("shutdown timeout = %q, want 180", form.Get("timeout"))
	}
	if form.Has("forceStop") || form.Has("forcestop") {
		t.Errorf("shutdown must never send forceStop: %q", sd.body)
	}
}

func TestErrorsDoNotLeakTheToken(t *testing.T) {
	c, _ := fakePVE(t, "", http.StatusUnauthorized)
	_, err := c.Status(context.Background())
	if err == nil {
		t.Fatal("want an error on 401")
	}
	if strings.Contains(err.Error(), "s3cr3t") || strings.Contains(err.Error(), c.baseURL) {
		t.Errorf("error leaks the token or address: %v", err)
	}
}

func TestNewValidates(t *testing.T) {
	cases := []struct{ url, node, id, secret string }{
		{"http://pve.example:8006", "pve", "u@pve!t", "x"}, // not https
		{"https://pve.example:8006", "", "u@pve!t", "x"},   // no node
		{"https://pve.example:8006", "pve", "", "x"},       // no token
		{"https://pve.example:8006", "pve", "u@pve", "x"},  // not a token ID
	}
	for _, tc := range cases {
		if _, err := New(tc.url, tc.node, 201, tc.id, tc.secret); err == nil {
			t.Errorf("New(%q, %q, %q) succeeded; want an error", tc.url, tc.node, tc.id)
		}
	}
}

func TestGuests(t *testing.T) {
	c, _ := fakePVE(t, "stopped", http.StatusOK)
	got, err := c.Guests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Guest{{"qemu", 201, "stopped"}, {"qemu", 105, "running"}, {"lxc", 300, "stopped"}}
	if len(got) != len(want) {
		t.Fatalf("Guests() = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("guest %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestShutdownHost(t *testing.T) {
	c, reqs := fakePVE(t, "stopped", http.StatusOK)
	if err := c.ShutdownHost(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := (*reqs)[0]
	if r.method != http.MethodPost || r.path != "/api2/json/nodes/pve/status" {
		t.Errorf("request = %s %s", r.method, r.path)
	}
	form, _ := url.ParseQuery(r.body)
	if form.Get("command") != "shutdown" || len(form) != 1 {
		t.Errorf("form = %q; want only command=shutdown, never reboot", r.body)
	}
}

func TestUnreachableIsNotAnHTTPError(t *testing.T) {
	// An answer, even a 401, means the host is up.
	c, _ := fakePVE(t, "", http.StatusUnauthorized)
	if _, err := c.Status(context.Background()); IsUnreachable(err) {
		t.Errorf("a 401 counted as unreachable: %v", err)
	}

	// A closed server answers nothing.
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	down, err := New(srv.URL, "pve", 201, "gpu-power@pve!controller", "s3cr3t")
	if err != nil {
		t.Fatal(err)
	}
	down.http = srv.Client()
	srv.Close()
	_, err = down.Status(context.Background())
	if !IsUnreachable(err) {
		t.Fatalf("closed server: %v; want unreachable", err)
	}
	if strings.Contains(err.Error(), down.baseURL) || strings.Contains(err.Error(), strings.TrimPrefix(down.baseURL, "https://")) {
		t.Errorf("unreachable error leaks the address: %v", err)
	}
}
