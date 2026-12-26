// Package docker is a small client for the few Docker Engine API calls that
// are needed. It also works with Podman and with socket proxies.
package docker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const requestTimeout = 30 * time.Second

// Client talks to one Docker host.
type Client struct {
	http   *http.Client
	base   string
	server atomic.Pointer[server]
}

// server is what Connect learnt about the host.
type server struct {
	version string        // path prefix, like /v1.44
	skew    time.Duration // clock of the host minus local clock
}

// Error is an error answered by the Docker API.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status) }

func hasStatus(err error, status int) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == status
}

func IsNotFound(err error) bool  { return hasStatus(err, http.StatusNotFound) }
func IsForbidden(err error) bool { return hasStatus(err, http.StatusForbidden) }

// IsUnsupported reports requests that will never succeed, such as reading the
// logs of a container using the "none" driver.
func IsUnsupported(err error) bool {
	return hasStatus(err, http.StatusNotImplemented) || hasStatus(err, http.StatusBadRequest) || IsForbidden(err)
}

// New prepares a client for unix:///path, tcp://host:port, http:// or
// https://. TLS certificates are searched in <certs>/<host> and <certs>.
func New(host, certs string) (*Client, error) {
	u, err := url.Parse(host)
	if err != nil {
		return nil, errors.New("invalid Docker host URL")
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	t := &http.Transport{
		DialContext:         dialer.DialContext,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     30 * time.Second,
		DisableCompression:  true,
	}
	c := &Client{http: &http.Client{Transport: t}}
	c.server.Store(&server{})
	switch u.Scheme {
	case "unix":
		path := u.Host + u.Path
		t.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", path)
		}
		c.base = "http://docker"
	case "tcp", "http", "https":
		if u.Host == "" {
			return nil, errors.New("invalid Docker host URL")
		}
		scheme := u.Scheme
		if scheme != "http" {
			conf, err := loadTLS(certs, u.Hostname())
			if err != nil {
				return nil, err
			}
			t.TLSClientConfig = conf
			if scheme == "tcp" {
				scheme = "http"
				if conf != nil {
					scheme = "https"
				}
			}
		}
		c.base = scheme + "://" + u.Host + strings.TrimRight(u.Path, "/")
	default:
		return nil, fmt.Errorf("unsupported Docker host scheme %q, use unix:// or tcp://", u.Scheme)
	}
	return c, nil
}

func loadTLS(certs, host string) (*tls.Config, error) {
	for _, dir := range []string{filepath.Join(certs, host), certs} {
		ca, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
		if err != nil {
			continue
		}
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("TLS certificates in %s: %w", dir, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return nil, fmt.Errorf("no certificate found in %s/ca.pem", dir)
		}
		return &tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: pool, ServerName: host}, nil
	}
	return nil, nil
}

// do sends a request; the caller closes the body.
func (c *Client) do(ctx context.Context, method, path string, query url.Values) (*http.Response, error) {
	target := c.base + c.server.Load().version + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, err
	}
	if resp.StatusCode < 400 {
		return resp, nil
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var answer struct{ Message string }
	if json.Unmarshal(data, &answer) != nil || answer.Message == "" {
		if answer.Message = strings.TrimSpace(string(data)); answer.Message == "" || strings.Contains(answer.Message, "<html") {
			answer.Message = http.StatusText(resp.StatusCode)
		}
	}
	return nil, &Error{resp.StatusCode, answer.Message}
}

func (c *Client) call(ctx context.Context, method, path string, query url.Values, timeout time.Duration, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.do(ctx, method, path, query)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Connect checks that the host answers and selects the API version.
func (c *Client) Connect(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	sent := time.Now()
	resp, err := c.do(ctx, http.MethodGet, "/_ping", nil)
	if err != nil {
		// The daemon may have been replaced by an older one.
		c.server.Store(&server{})
		return err
	}
	defer resp.Body.Close()
	s := &server{version: apiVersion(resp.Header.Get("Api-Version"))}
	if date, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		s.skew = clockSkew(date, sent, time.Now())
	}
	c.server.Store(s)
	return nil
}

// clockSkew compares the date of a response, truncated to the second, with the
// local clock. It is zero unless both clocks really differ.
func clockSkew(date, sent, received time.Time) time.Duration {
	if earliest := date.Sub(received); earliest > 0 {
		return earliest
	}
	return min(0, date.Add(time.Second).Sub(sent))
}

// Now is the time on the Docker host, late by one second at most.
func (c *Client) Now() time.Time { return time.Now().Add(c.server.Load().skew) }

// Ping checks that the host still answers.
func (c *Client) Ping(ctx context.Context) error {
	return c.call(ctx, http.MethodGet, "/_ping", nil, 10*time.Second, nil)
}

// newestTested is the most recent API this client was tested with. Older
// daemons get requests in their own version.
const newestTested = 57

func apiVersion(server string) string {
	major, minor, ok := strings.Cut(server, ".")
	n, err := strconv.Atoi(minor)
	if !ok || major != "1" || err != nil {
		return "" // let the daemon choose
	}
	return "/v1." + strconv.Itoa(min(n, newestTested))
}

type Info struct {
	Name  string
	Swarm struct {
		NodeID           string
		ControlAvailable bool
	}
}

func (c *Client) Info(ctx context.Context) (Info, error) {
	var out Info
	return out, c.call(ctx, http.MethodGet, "/info", nil, requestTimeout, &out)
}

// Container is the result of an inspection.
type Container struct {
	ID    string
	Name  string
	State struct {
		Status    string
		Running   bool
		StartedAt time.Time
	}
	Config struct {
		Image  string
		Labels map[string]string
		Tty    bool
	}
}

// Running lists the IDs of the running containers.
func (c *Client) Running(ctx context.Context) ([]string, error) {
	var list []struct {
		ID string `json:"Id"`
	}
	if err := c.call(ctx, http.MethodGet, "/containers/json", nil, requestTimeout, &list); err != nil {
		return nil, err
	}
	ids := make([]string, len(list))
	for i := range list {
		ids[i] = list[i].ID
	}
	return ids, nil
}

// Inspect accepts an ID or a name.
func (c *Client) Inspect(ctx context.Context, id string) (Container, error) {
	var out Container
	err := c.call(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, requestTimeout, &out)
	out.Name = strings.TrimPrefix(out.Name, "/")
	return out, err
}

// ServiceLabels returns the labels of a swarm service (managers only).
func (c *Client) ServiceLabels(ctx context.Context, id string) (map[string]string, error) {
	var out struct {
		Spec struct{ Labels map[string]string }
	}
	err := c.call(ctx, http.MethodGet, "/services/"+url.PathEscape(id), nil, requestTimeout, &out)
	return out.Spec.Labels, err
}

// Do runs start, stop or restart and waits for the end of the operation.
func (c *Client) Do(ctx context.Context, action, id string) error {
	return c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/"+action, nil, 2*time.Minute, nil)
}

// Event is a container event.
type Event struct {
	Type, Action string
	Actor        struct {
		ID         string
		Attributes map[string]string
	}
	TimeNano int64 `json:"timeNano"`
	Time     int64 `json:"time"`
}

// Events calls fn for each container event until the stream ends. ready is
// called as soon as the subscription is active.
func (c *Client) Events(ctx context.Context, actions []string, since time.Time, ready func(), fn func(Event)) error {
	filters, _ := json.Marshal(map[string][]string{"type": {"container"}, "event": actions})
	query := url.Values{"filters": {string(filters)}}
	if !since.IsZero() {
		query.Set("since", timestamp(since))
	}
	resp, err := c.do(ctx, http.MethodGet, "/events", query)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	ready()
	dec := json.NewDecoder(resp.Body)
	for {
		var e Event
		if err := dec.Decode(&e); err != nil {
			return err
		}
		fn(e)
	}
}

func timestamp(t time.Time) string {
	return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond())
}
