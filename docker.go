package main

// Minimal Docker Engine API client over the unix socket. Mr-DNA only needs a
// handful of endpoints, so it talks HTTP directly instead of pulling in the
// moby SDK (smaller image, no SDK version churn).

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const dockerAPI = "/v1.44" // Docker 25+; Docker 29 dropped everything older

type Docker struct {
	http *http.Client
	host string // as configured, e.g. unix:///var/run/docker.sock or tcp://proxy:2375
	base string // URL prefix for requests
}

// NewDocker connects to a Docker daemon the way the Docker CLI does:
// unix:///path, or tcp://host[:port] (plain HTTP, or TLS when
// DOCKER_TLS_VERIFY / DOCKER_CERT_PATH are set, with ca.pem, cert.pem and
// key.pem from DOCKER_CERT_PATH). tcp:// is how socket proxies are reached.
func NewDocker(host string) (*Docker, error) {
	u, err := url.Parse(host)
	if err != nil || u.Scheme == "" {
		return nil, fmt.Errorf("docker host %q: expected unix:///path/docker.sock or tcp://host:port", host)
	}
	switch u.Scheme {
	case "unix":
		sock := u.Path
		if sock == "" {
			return nil, fmt.Errorf("docker host %q: no socket path", host)
		}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
		}
		return &Docker{http: &http.Client{Transport: tr}, host: host, base: "http://docker"}, nil
	case "tcp", "http", "https":
		useTLS := u.Scheme == "https" || os.Getenv("DOCKER_TLS_VERIFY") != "" || os.Getenv("DOCKER_CERT_PATH") != ""
		port := u.Port()
		if port == "" {
			port = "2375"
			if useTLS {
				port = "2376"
			}
		}
		addr := net.JoinHostPort(u.Hostname(), port)
		tr := &http.Transport{Proxy: nil}
		scheme := "http"
		if useTLS {
			tc, err := dockerTLS()
			if err != nil {
				return nil, err
			}
			tr.TLSClientConfig = tc
			scheme = "https"
		}
		return &Docker{http: &http.Client{Transport: tr}, host: host, base: scheme + "://" + addr}, nil
	default:
		return nil, fmt.Errorf("docker host %q: %s:// isn't supported; mount the socket (unix://) or use a socket proxy (tcp://)", host, u.Scheme)
	}
}

// dockerTLS builds the client TLS config from DOCKER_CERT_PATH like the CLI.
func dockerTLS() (*tls.Config, error) {
	dir := os.Getenv("DOCKER_CERT_PATH")
	if dir == "" {
		dir = os.Getenv("DOCKER_CONFIG")
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if ca, err := os.ReadFile(filepath.Join(dir, "ca.pem")); err == nil {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return nil, fmt.Errorf("DOCKER_CERT_PATH: %s/ca.pem has no certificates", dir)
		}
		tc.RootCAs = pool
	} else if os.Getenv("DOCKER_TLS_VERIFY") != "" {
		return nil, fmt.Errorf("DOCKER_TLS_VERIFY is set but %s/ca.pem can't be read: %v", dir, err)
	}
	cert, kerr := os.Stat(filepath.Join(dir, "cert.pem"))
	if kerr == nil && cert.Mode().IsRegular() {
		c, err := tls.LoadX509KeyPair(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
		if err != nil {
			return nil, fmt.Errorf("DOCKER_CERT_PATH client certificate: %w", err)
		}
		tc.Certificates = []tls.Certificate{c}
	}
	if os.Getenv("DOCKER_TLS_VERIFY") == "" {
		tc.InsecureSkipVerify = true //nolint:gosec // matches the Docker CLI: DOCKER_TLS without VERIFY
	}
	return tc, nil
}

// Host is the daemon address as configured.
func (d *Docker) Host() string { return d.host }

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("docker api %d: %s", e.Status, e.Message) }

func (d *Docker) do(ctx context.Context, method, path string, q url.Values, body any, hdr map[string]string) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	u := d.base + dockerAPI + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotModified {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var m struct{ Message string }
		if json.Unmarshal(b, &m) != nil || m.Message == "" {
			m.Message = strings.TrimSpace(string(b))
		}
		return nil, &apiError{resp.StatusCode, m.Message}
	}
	return resp, nil
}

func (d *Docker) json(ctx context.Context, method, path string, q url.Values, body, out any) error {
	resp, err := d.do(ctx, method, path, q, body, nil)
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

// ---- types (only the fields Mr-DNA reads) ----

type ContainerSummary struct {
	ID         string            `json:"Id"`
	Names      []string          `json:"Names"`
	Image      string            `json:"Image"`
	State      string            `json:"State"`
	Labels     map[string]string `json:"Labels"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode"`
	} `json:"HostConfig"`
}

type ContainerJSON struct {
	ID      string `json:"Id"`
	Name    string `json:"Name"`
	Image   string `json:"Image"` // image ID
	Created string `json:"Created"`
	State   struct {
		Status   string `json:"Status"`
		Running  bool   `json:"Running"`
		ExitCode int    `json:"ExitCode"`
		Health   *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	RestartCount int `json:"RestartCount"`
	Config       struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
		Tty    bool              `json:"Tty"`
	} `json:"Config"`
	HostConfig struct {
		NetworkMode     string                       `json:"NetworkMode"`
		PublishAllPorts bool                         `json:"PublishAllPorts"`
		PortBindings    map[string][]json.RawMessage `json:"PortBindings"`
	} `json:"HostConfig"`

	raw json.RawMessage
}

type ImageJSON struct {
	ID          string   `json:"Id"`
	RepoTags    []string `json:"RepoTags"`
	RepoDigests []string `json:"RepoDigests"`
	Created     string   `json:"Created"`
	Config      struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`

	raw json.RawMessage
}

// ---- containers ----

func (d *Docker) ListContainers(ctx context.Context, all bool) ([]ContainerSummary, error) {
	q := url.Values{}
	if all {
		q.Set("all", "1")
	}
	var out []ContainerSummary
	return out, d.json(ctx, "GET", "/containers/json", q, nil, &out)
}

func (d *Docker) InspectContainer(ctx context.Context, id string) (*ContainerJSON, error) {
	resp, err := d.do(ctx, "GET", "/containers/"+url.PathEscape(id)+"/json", nil, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	c := &ContainerJSON{raw: b}
	return c, json.Unmarshal(b, c)
}

func (d *Docker) StopContainer(ctx context.Context, id string) error {
	return d.json(ctx, "POST", "/containers/"+url.PathEscape(id)+"/stop", nil, nil, nil)
}

func (d *Docker) StartContainer(ctx context.Context, id string) error {
	return d.json(ctx, "POST", "/containers/"+url.PathEscape(id)+"/start", nil, nil, nil)
}

func (d *Docker) RemoveContainer(ctx context.Context, id string, force bool) error {
	q := url.Values{}
	if force {
		q.Set("force", "1")
	}
	return d.json(ctx, "DELETE", "/containers/"+url.PathEscape(id), q, nil, nil)
}

func (d *Docker) RenameContainer(ctx context.Context, id, name string) error {
	return d.json(ctx, "POST", "/containers/"+url.PathEscape(id)+"/rename", url.Values{"name": {name}}, nil, nil)
}

func (d *Docker) CreateContainer(ctx context.Context, name string, body map[string]any) (string, error) {
	var out struct {
		ID string `json:"Id"`
	}
	err := d.json(ctx, "POST", "/containers/create", url.Values{"name": {name}}, body, &out)
	return out.ID, err
}

func (d *Docker) ConnectNetwork(ctx context.Context, network, container string, endpoint map[string]any) error {
	return d.json(ctx, "POST", "/networks/"+url.PathEscape(network)+"/connect", nil,
		map[string]any{"Container": container, "EndpointConfig": endpoint}, nil)
}

// Logs returns the last n lines of a container's stdout+stderr.
func (d *Docker) Logs(ctx context.Context, id string, n int, tty bool) string {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {fmt.Sprint(n)}}
	resp, err := d.do(ctx, "GET", "/containers/"+url.PathEscape(id)+"/logs", q, nil, nil)
	if err != nil {
		return "(logs unavailable: " + err.Error() + ")"
	}
	defer resp.Body.Close()
	body := io.LimitReader(resp.Body, 256<<10)
	if tty {
		b, _ := io.ReadAll(body)
		return string(b)
	}
	// multiplexed stream: 8-byte header [stream,0,0,0,size(be uint32)]
	var buf strings.Builder
	r := bufio.NewReader(body)
	hdr := make([]byte, 8)
	for {
		if _, err := io.ReadFull(r, hdr); err != nil {
			break
		}
		size := binary.BigEndian.Uint32(hdr[4:])
		if _, err := io.CopyN(&buf, r, int64(size)); err != nil {
			break
		}
	}
	return buf.String()
}

// ---- images ----

func (d *Docker) InspectImage(ctx context.Context, id string) (*ImageJSON, error) {
	resp, err := d.do(ctx, "GET", "/images/"+id+"/json", nil, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	im := &ImageJSON{raw: b}
	return im, json.Unmarshal(b, im)
}

// PullImage pulls repo:tag. auth is the registry credential (may be nil).
func (d *Docker) PullImage(ctx context.Context, repo, tag string, auth *registryAuth) error {
	hdr := map[string]string{}
	if auth != nil {
		b, _ := json.Marshal(auth)
		hdr["X-Registry-Auth"] = base64.URLEncoding.EncodeToString(b)
	}
	resp, err := d.do(ctx, "POST", "/images/create", url.Values{"fromImage": {repo}, "tag": {tag}}, nil, hdr)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var msg struct {
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := dec.Decode(&msg); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if msg.Error != "" {
			return fmt.Errorf("pull %s:%s: %s", repo, tag, msg.Error)
		}
	}
}

func (d *Docker) TagImage(ctx context.Context, id, repo, tag string) error {
	return d.json(ctx, "POST", "/images/"+id+"/tag", url.Values{"repo": {repo}, "tag": {tag}}, nil, nil)
}

func (d *Docker) RemoveImage(ctx context.Context, id string) error {
	return d.json(ctx, "DELETE", "/images/"+id, nil, nil, nil)
}

type registryAuth struct {
	Username      string `json:"username,omitempty"`
	Password      string `json:"password,omitempty"`
	IdentityToken string `json:"identitytoken,omitempty"`
	ServerAddress string `json:"serveraddress,omitempty"`
}

// ---- health ----

// WaitHealthy waits until the container is healthy (if it has a healthcheck)
// or has stayed running without restarting for stable (if it doesn't).
func (d *Docker) WaitHealthy(ctx context.Context, id string, timeout, stable time.Duration) error {
	deadline := time.Now().Add(timeout)
	var runningSince time.Time
	startRestarts := -1
	for {
		c, err := d.InspectContainer(ctx, id)
		if err != nil {
			return err
		}
		if startRestarts < 0 {
			startRestarts = c.RestartCount
		}
		switch {
		case !c.State.Running && c.State.Status != "restarting" && c.State.Status != "created":
			return fmt.Errorf("container %s is %s (exit code %d)", short(c.Name), c.State.Status, c.State.ExitCode)
		case c.RestartCount > startRestarts:
			return fmt.Errorf("container %s restarted %d time(s) after the update", short(c.Name), c.RestartCount-startRestarts)
		case c.State.Health != nil:
			switch c.State.Health.Status {
			case "healthy":
				return nil
			case "unhealthy":
				return fmt.Errorf("container %s healthcheck reports unhealthy", short(c.Name))
			}
		case c.State.Running:
			if runningSince.IsZero() {
				runningSince = time.Now()
			} else if time.Since(runningSince) >= stable {
				return nil
			}
		}
		if time.Now().After(deadline) {
			if c.State.Health != nil {
				return fmt.Errorf("container %s not healthy after %s (health: %s)", short(c.Name), timeout, c.State.Health.Status)
			}
			return fmt.Errorf("container %s not stable after %s (state: %s)", short(c.Name), timeout, c.State.Status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func short(name string) string { return strings.TrimPrefix(name, "/") }
