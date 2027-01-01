package runner

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	stdpath "path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
)

const (
	k8sInClusterTokenPath     = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	k8sInClusterCAPath        = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	k8sInClusterNamespacePath = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
	k8sJobContainerName       = "job"
	k8sWorkspaceVolumeName    = "workspace"
)

// k8sClient is a minimal, zero-dependency Kubernetes REST + WebSocket Exec
// client using only namespace-scoped least-privilege Pod/Secret APIs.
type k8sClient struct {
	apiServer string
	token     string
	namespace string
	http      *http.Client
	tlsCfg    *tls.Config
}

func newK8sClient(cfg K8sConfig) (*k8sClient, error) {
	api := strings.TrimRight(strings.TrimSpace(cfg.APIServer), "/")
	if api == "" {
		host := os.Getenv("KUBERNETES_SERVICE_HOST")
		port := os.Getenv("KUBERNETES_SERVICE_PORT")
		if host == "" || port == "" {
			return nil, errors.New("kubernetes executor requires in-cluster config (KUBERNETES_SERVICE_HOST/PORT) or kubernetes.api_server")
		}
		api = "https://" + net.JoinHostPort(host, port)
	}
	tok := strings.TrimSpace(cfg.Token)
	if tok == "" && cfg.TokenFile != "" {
		b, err := os.ReadFile(cfg.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("kubernetes token file: %w", err)
		}
		tok = strings.TrimSpace(string(b))
	}
	if tok == "" {
		if b, err := os.ReadFile(k8sInClusterTokenPath); err == nil {
			tok = strings.TrimSpace(string(b))
		}
	}
	ns := strings.TrimSpace(cfg.Namespace)
	if ns == "" {
		if b, err := os.ReadFile(k8sInClusterNamespacePath); err == nil {
			ns = strings.TrimSpace(string(b))
		}
	}
	if ns == "" {
		ns = "default"
	}
	tlsCfg := &tls.Config{InsecureSkipVerify: cfg.InsecureSkipVerify}
	caPath := strings.TrimSpace(cfg.CAFile)
	if caPath == "" {
		if _, err := os.Stat(k8sInClusterCAPath); err == nil {
			caPath = k8sInClusterCAPath
		}
	}
	if caPath != "" {
		pemBytes, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("kubernetes ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("kubernetes ca_file %s: invalid PEM", caPath)
		}
		tlsCfg.RootCAs = pool
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	return &k8sClient{
		apiServer: api,
		token:     tok,
		namespace: ns,
		http:      &http.Client{Transport: tr, Timeout: 60 * time.Second},
		tlsCfg:    tlsCfg,
	}, nil
}

func (c *k8sClient) doJSON(ctx context.Context, method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiServer+path, body)
	if err != nil {
		return 0, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, fmt.Errorf("kubernetes %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	if out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out); err != nil {
			return resp.StatusCode, err
		}
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	}
	return resp.StatusCode, nil
}

func (c *k8sClient) getText(ctx context.Context, path string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiServer+path, nil)
	if err != nil {
		return "", err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("kubernetes GET %s: %s", path, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return string(b), err
}

// execContainer runs command inside container of podName via Kubernetes
// WebSocket exec subprotocol (v5.channel.k8s.io / v4.channel.k8s.io).
func (c *k8sClient) execContainer(ctx context.Context, podName, container string, command []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	u, err := url.Parse(c.apiServer)
	if err != nil {
		return -1, err
	}
	q := url.Values{
		"container": {container},
		"stdout":    {"true"},
		"stderr":    {"true"},
	}
	if stdin != nil {
		q.Set("stdin", "true")
	}
	for _, arg := range command {
		q.Add("command", arg)
	}
	execPath := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/exec?%s", url.PathEscape(c.namespace), url.PathEscape(podName), q.Encode())

	host := u.Host
	if !strings.Contains(host, ":") {
		if u.Scheme == "https" {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	if u.Scheme == "https" {
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: c.tlsCfg}
		conn, err = tlsDialer.DialContext(ctx, "tcp", host)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", host)
	}
	if err != nil {
		return -1, fmt.Errorf("k8s exec dial: %w", err)
	}
	defer conn.Close()

	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()

	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	var reqBuf strings.Builder
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", execPath)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", u.Host)
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", wsKey)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	reqBuf.WriteString("Sec-WebSocket-Protocol: v5.channel.k8s.io, v4.channel.k8s.io\r\n")
	if c.token != "" {
		fmt.Fprintf(&reqBuf, "Authorization: Bearer %s\r\n", c.token)
	}
	reqBuf.WriteString("\r\n")
	if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
		return -1, fmt.Errorf("k8s exec handshake write: %w", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		return -1, fmt.Errorf("k8s exec handshake read: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
		return -1, fmt.Errorf("k8s exec upgrade failed: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	wantAccept := wsAcceptKey(wsKey)
	if got := resp.Header.Get("Sec-WebSocket-Accept"); got != wantAccept {
		return -1, fmt.Errorf("k8s exec invalid Sec-WebSocket-Accept")
	}

	var writeMu sync.Mutex
	sendFrame := func(opcode byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wsWriteFrame(conn, opcode, payload, true)
	}

	if stdin != nil {
		go func() {
			buf := make([]byte, 32*1024)
			for {
				n, rerr := stdin.Read(buf)
				if n > 0 {
					msg := make([]byte, 1+n)
					msg[0] = 0 // channel 0 = stdin
					copy(msg[1:], buf[:n])
					if sendFrame(wsOpBinary, msg) != nil {
						return
					}
				}
				if rerr != nil {
					// v5.channel.k8s.io close-stdin signal (channel 255, target channel 0).
					_ = sendFrame(wsOpBinary, []byte{255, 0})
					return
				}
			}
		}()
	}

	exitCode := 0
	var statusPayload bytes.Buffer
	for {
		op, data, err := wsReadFrame(br)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return -1, ctx.Err()
			}
			return -1, fmt.Errorf("k8s exec frame read: %w", err)
		}
		switch op {
		case wsOpClose:
			return parseK8sExecStatus(statusPayload.Bytes(), exitCode)
		case wsOpPing:
			_ = sendFrame(wsOpPong, data)
		case wsOpBinary, wsOpText:
			if len(data) < 1 {
				continue
			}
			ch := data[0]
			payload := data[1:]
			switch ch {
			case 1:
				if stdout != nil && len(payload) > 0 {
					_, _ = stdout.Write(payload)
				}
			case 2:
				if stderr != nil && len(payload) > 0 {
					_, _ = stderr.Write(payload)
				}
			case 3:
				statusPayload.Write(payload)
			}
		}
	}
	return parseK8sExecStatus(statusPayload.Bytes(), exitCode)
}

func parseK8sExecStatus(raw []byte, fallback int) (int, error) {
	if len(raw) == 0 {
		return fallback, nil
	}
	var st struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Reason  string `json:"reason"`
		Details *struct {
			Causes []struct {
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"causes"`
		} `json:"details"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return fallback, nil
	}
	if st.Status == "Success" {
		return 0, nil
	}
	if st.Reason == "NonZeroExitCode" && st.Details != nil {
		for _, c := range st.Details.Causes {
			if c.Reason == "ExitCode" {
				if code, err := strconv.Atoi(c.Message); err == nil {
					return code, nil
				}
			}
		}
	}
	if st.Message != "" {
		return 1, errors.New(st.Message)
	}
	return 1, nil
}

// ---------------------------------------------------------------- WebSocket RFC 6455 helpers

const (
	wsOpText   byte = 0x1
	wsOpBinary byte = 0x2
	wsOpClose  byte = 0x8
	wsOpPing   byte = 0x9
	wsOpPong   byte = 0xA
)

func wsAcceptKey(key string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, key+"258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func wsWriteFrame(w io.Writer, opcode byte, payload []byte, masked bool) error {
	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0f) // FIN=1
	n := len(payload)
	idx := 2
	maskBit := byte(0)
	if masked {
		maskBit = 0x80
	}
	switch {
	case n < 126:
		hdr[1] = maskBit | byte(n)
	case n <= 65535:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		idx = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		idx = 10
	}
	var mask [4]byte
	if masked {
		_, _ = rand.Read(mask[:])
		copy(hdr[idx:idx+4], mask[:])
		idx += 4
	}
	if _, err := w.Write(hdr[:idx]); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	if !masked {
		_, err := w.Write(payload)
		return err
	}
	out := make([]byte, n)
	for i := 0; i < n; i++ {
		out[i] = payload[i] ^ mask[i%4]
	}
	_, err := w.Write(out)
	return err
}

func wsReadFrame(r *bufio.Reader) (byte, []byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	opcode := h[0] & 0x0f
	masked := (h[1] & 0x80) != 0
	length := uint64(h[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > 16<<20 {
		return 0, nil, errors.New("websocket frame exceeds 16 MiB limit")
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return opcode, payload, nil
}

// ---------------------------------------------------------------- Kubernetes Executor

// kubernetesExecutor runs each CI job in an isolated ephemeral Pod with a
// per-job Secret for environment variables/secrets, sibling service containers,
// strict Pod Security Context defaults, and reliable cleanup.
type kubernetesExecutor struct {
	client     *k8sClient
	cfg        K8sConfig
	runnerCfg  Config
	owner      string
	podName    string
	secretName string
	jobID      int64
	attempt    int
	image      string
	ws         string
	env        map[string]string
	services   []ci.Service
	timeout    time.Duration
	created    bool
	secretMade bool
	mu         sync.Mutex
	stopped    bool
}

func (r *Runner) kubernetesExecutor(p *ci.JobPayload, ws string, env map[string]string) (*kubernetesExecutor, error) {
	cl, err := newK8sClient(r.cfg.Kubernetes)
	if err != nil {
		return nil, err
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	suffix := hex.EncodeToString(rnd[:])
	base := fmt.Sprintf("frg-job-%d-%d-%s", p.JobID, p.Attempt, suffix)
	owner := "runner"
	if r.area != nil && r.area.id() != "" {
		owner = r.area.id()
	}
	return &kubernetesExecutor{
		client:     cl,
		cfg:        r.cfg.Kubernetes,
		runnerCfg:  r.cfg,
		owner:      owner,
		podName:    base,
		secretName: base + "-env",
		jobID:      p.JobID,
		attempt:    p.Attempt,
		image:      p.Spec.Image,
		ws:         ws,
		env:        env,
		services:   p.Spec.Services,
		timeout:    p.Spec.Timeout,
	}, nil
}

func (k *kubernetesExecutor) buildSecretManifest() map[string]any {
	stringData := make(map[string]string, len(k.env))
	for ek, ev := range k.env {
		stringData[ek] = ev
	}
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      k.secretName,
			"namespace": k.client.namespace,
			"labels": map[string]string{
				"app.kubernetes.io/managed-by": "frg-runner",
				"frg.dev/job-id":               strconv.FormatInt(k.jobID, 10),
				"frg.dev/runner":               k.owner,
			},
		},
		"type":       "Opaque",
		"stringData": stringData,
	}
}

func (k *kubernetesExecutor) buildPodManifest() map[string]any {
	pullPolicy := k.cfg.ImagePullPolicy
	if pullPolicy == "" {
		if k.runnerCfg.Pull == "missing" {
			pullPolicy = "IfNotPresent"
		} else {
			pullPolicy = "Always"
		}
	}
	automount := false
	if k.cfg.AutomountServiceAccountTok != nil {
		automount = *k.cfg.AutomountServiceAccountTok
	}
	seccompType := k.cfg.SeccompProfile
	if seccompType == "" {
		seccompType = "RuntimeDefault"
	}
	podSecCtx := map[string]any{
		"seccompProfile": map[string]any{"type": seccompType},
	}
	if k.cfg.RunAsNonRoot != nil {
		podSecCtx["runAsNonRoot"] = *k.cfg.RunAsNonRoot
	}
	if k.cfg.RunAsUser != nil {
		podSecCtx["runAsUser"] = *k.cfg.RunAsUser
	}
	if k.cfg.RunAsGroup != nil {
		podSecCtx["runAsGroup"] = *k.cfg.RunAsGroup
	}
	if k.cfg.FSGroup != nil {
		podSecCtx["fsGroup"] = *k.cfg.FSGroup
	}

	containerSecCtx := map[string]any{
		"allowPrivilegeEscalation": false,
		"capabilities": map[string]any{
			"drop": []string{"ALL"},
		},
	}
	if len(k.runnerCfg.CapAdd) > 0 {
		containerSecCtx["capabilities"].(map[string]any)["add"] = k.runnerCfg.CapAdd
	}

	resources := map[string]any{}
	reqs := map[string]string{}
	lims := map[string]string{}
	if k.cfg.CPURequest != "" {
		reqs["cpu"] = k.cfg.CPURequest
	}
	if k.cfg.MemoryRequest != "" {
		reqs["memory"] = k.cfg.MemoryRequest
	}
	if k.cfg.EphemeralStorageRequest != "" {
		reqs["ephemeral-storage"] = k.cfg.EphemeralStorageRequest
	}
	if v := k.cfg.CPULimit; v != "" {
		lims["cpu"] = v
	} else if k.runnerCfg.CPUs != "" {
		lims["cpu"] = k.runnerCfg.CPUs
	}
	if v := k.cfg.MemoryLimit; v != "" {
		lims["memory"] = v
	} else if k.runnerCfg.Memory != "" {
		lims["memory"] = k.runnerCfg.Memory
	}
	if k.cfg.EphemeralStorageLimit != "" {
		lims["ephemeral-storage"] = k.cfg.EphemeralStorageLimit
	}
	if len(reqs) > 0 {
		resources["requests"] = reqs
	}
	if len(lims) > 0 {
		resources["limits"] = lims
	}

	wsMount := []map[string]any{{"name": k8sWorkspaceVolumeName, "mountPath": "/workspace"}}
	mainContainer := map[string]any{
		"name":            k8sJobContainerName,
		"image":           k.image,
		"imagePullPolicy": pullPolicy,
		"workingDir":      "/workspace",
		"command":         []string{"sh", "-c", "trap 'exit 0' TERM; while :; do sleep 3600 & wait $!; done"},
		"volumeMounts":    wsMount,
		"securityContext": containerSecCtx,
	}
	if len(k.env) > 0 {
		mainContainer["envFrom"] = []map[string]any{
			{"secretRef": map[string]any{"name": k.secretName}},
		}
	}
	if len(resources) > 0 {
		mainContainer["resources"] = resources
	}

	containers := []map[string]any{mainContainer}
	for _, s := range k.services {
		sc := map[string]any{
			"name":            "svc-" + s.Name,
			"image":           s.Image,
			"imagePullPolicy": pullPolicy,
			"securityContext": map[string]any{
				"allowPrivilegeEscalation": false,
				"capabilities":             map[string]any{"drop": []string{"ALL"}},
			},
		}
		if len(s.Entrypoint) > 0 {
			sc["command"] = []string(s.Entrypoint)
		}
		if len(s.Command) > 0 {
			sc["args"] = []string(s.Command)
		}
		if len(s.Env) > 0 {
			var envList []map[string]string
			for ek, ev := range s.Env {
				envList = append(envList, map[string]string{"name": ek, "value": ev})
			}
			sc["env"] = envList
		}
		if len(resources) > 0 {
			sc["resources"] = resources
		}
		containers = append(containers, sc)
	}

	var initContainers []map[string]any
	for _, ic := range k.cfg.InitContainers {
		c := map[string]any{
			"name":            ic.Name,
			"image":           ic.Image,
			"imagePullPolicy": pullPolicy,
			"volumeMounts":    wsMount,
			"securityContext": containerSecCtx,
		}
		if len(ic.Command) > 0 {
			c["command"] = ic.Command
		}
		if len(ic.Args) > 0 {
			c["args"] = ic.Args
		}
		initContainers = append(initContainers, c)
	}

	emptyDir := map[string]any{}
	if k.cfg.WorkspaceSizeLimit != "" {
		emptyDir["sizeLimit"] = k.cfg.WorkspaceSizeLimit
	}
	spec := map[string]any{
		"restartPolicy":                "Never",
		"automountServiceAccountToken": automount,
		"securityContext":              podSecCtx,
		"volumes": []map[string]any{
			{"name": k8sWorkspaceVolumeName, "emptyDir": emptyDir},
		},
		"containers": containers,
	}
	if len(initContainers) > 0 {
		spec["initContainers"] = initContainers
	}
	if k.cfg.ServiceAccount != "" {
		spec["serviceAccountName"] = k.cfg.ServiceAccount
	}
	if len(k.cfg.ImagePullSecrets) > 0 {
		ips := make([]map[string]string, len(k.cfg.ImagePullSecrets))
		for i, s := range k.cfg.ImagePullSecrets {
			ips[i] = map[string]string{"name": s}
		}
		spec["imagePullSecrets"] = ips
	}
	if len(k.cfg.NodeSelector) > 0 {
		spec["nodeSelector"] = k.cfg.NodeSelector
	}
	if len(k.cfg.Tolerations) > 0 {
		spec["tolerations"] = k.cfg.Tolerations
	}
	if len(k.cfg.Affinity) > 0 {
		spec["affinity"] = k.cfg.Affinity
	}
	if k.timeout > 0 {
		spec["activeDeadlineSeconds"] = int64(k.timeout/time.Second) + 120
	}

	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      k.podName,
			"namespace": k.client.namespace,
			"labels": map[string]string{
				"app.kubernetes.io/managed-by": "frg-runner",
				"frg.dev/job-id":               strconv.FormatInt(k.jobID, 10),
				"frg.dev/attempt":              strconv.Itoa(k.attempt),
				"frg.dev/runner":               k.owner,
			},
		},
		"spec": spec,
	}
}

func (k *kubernetesExecutor) Start(ctx context.Context, out io.Writer) error {
	if _, _, err := partitionEnv(k.env); err != nil {
		return fmt.Errorf("invalid environment: %w", err)
	}
	nsPath := "/api/v1/namespaces/" + url.PathEscape(k.client.namespace)

	if len(k.env) > 0 {
		if _, err := k.client.doJSON(ctx, http.MethodPost, nsPath+"/secrets", k.buildSecretManifest(), nil); err != nil {
			return fmt.Errorf("create job secret: %w", err)
		}
		k.secretMade = true
	}

	if _, err := k.client.doJSON(ctx, http.MethodPost, nsPath+"/pods", k.buildPodManifest(), nil); err != nil {
		return fmt.Errorf("create job pod: %w", err)
	}
	k.created = true
	fmt.Fprintf(out, "%spod %s/%s created%s\n", cDim, k.client.namespace, k.podName, cReset)

	if err := k.waitPodRunning(ctx, out); err != nil {
		return err
	}
	if err := k.pushWorkspace(ctx); err != nil {
		return fmt.Errorf("sync workspace into pod: %w", err)
	}
	return k.waitServices(ctx, out)
}

func (k *kubernetesExecutor) waitPodRunning(ctx context.Context, out io.Writer) error {
	poll := k.cfg.PollInterval
	if poll <= 0 {
		poll = time.Second
	}
	podPath := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", url.PathEscape(k.client.namespace), url.PathEscape(k.podName))
	for {
		var pod struct {
			Status struct {
				Phase             string `json:"phase"`
				Message           string `json:"message"`
				ContainerStatuses []struct {
					Name  string `json:"name"`
					State struct {
						Running    *struct{} `json:"running"`
						Terminated *struct {
							Reason  string `json:"reason"`
							Message string `json:"message"`
						} `json:"terminated"`
						Waiting *struct {
							Reason  string `json:"reason"`
							Message string `json:"message"`
						} `json:"waiting"`
					} `json:"state"`
				} `json:"containerStatuses"`
			} `json:"status"`
		}
		if _, err := k.client.doJSON(ctx, http.MethodGet, podPath, nil, &pod); err != nil {
			return err
		}
		switch pod.Status.Phase {
		case "Running":
			return nil
		case "Failed", "Succeeded":
			return fmt.Errorf("pod entered phase %s: %s", pod.Status.Phase, pod.Status.Message)
		}
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.State.Waiting != nil {
				switch cs.State.Waiting.Reason {
				case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "CreateContainerConfigError":
					return fmt.Errorf("container %s failed to start (%s): %s", cs.Name, cs.State.Waiting.Reason, cs.State.Waiting.Message)
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

func (k *kubernetesExecutor) waitServices(ctx context.Context, out io.Writer) error {
	for _, s := range k.services {
		probeCmd := s.EffectiveReadyCommand()
		if probeCmd == "" {
			fmt.Fprintf(out, "%sservice %s started in pod (%s)%s\n", cDim, s.Name, s.Image, cReset)
			continue
		}
		start := time.Now()
		limit := s.ReadyWithin()
		interval := s.ReadyInterval()
		if k.cfg.PollInterval > 0 && k.cfg.PollInterval < interval {
			interval = k.cfg.PollInterval
		}
		rctx, cancel := context.WithTimeout(ctx, limit)
		var lastOut tail // it says what it wants
		ready := false
		for !ready {
			lastOut = tail{}
			code, err := k.client.execContainer(rctx, k.podName, "svc-"+s.Name, []string{"sh", "-c", probeCmd}, nil, &lastOut, &lastOut)
			if err == nil && code == 0 {
				ready = true
				break
			}
			if ctx.Err() != nil {
				cancel()
				return ctx.Err()
			}
			select {
			case <-rctx.Done():
				cancel()
				k.serviceLog(s, out)
				return fmt.Errorf("service %s: not ready after %s: %s", s.Name, limit, clipOutput(strings.TrimSpace(lastOut.String())))
			case <-time.After(interval):
			}
		}
		cancel()
		fmt.Fprintf(out, "%sservice %s is ready (%s)%s\n", cDim, s.Name, time.Since(start).Round(100*time.Millisecond), cReset)
	}
	return nil
}

// pushWorkspace streams the local checked-out workspace tarball into the Pod's
// /workspace directory.
func (k *kubernetesExecutor) pushWorkspace(ctx context.Context) error {
	if k.ws == "" {
		return nil
	}
	root, err := os.OpenRoot(k.ws)
	if err != nil {
		return err
	}
	defer root.Close()
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || p == "." {
				return walkErr
			}
			if d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			hdr, err := tar.FileInfoHeader(fi, "")
			if err != nil {
				return err
			}
			hdr.Name = p
			hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if !d.Type().IsRegular() {
				return nil
			}
			f, err := root.Open(p)
			if err != nil {
				return err
			}
			_, cerr := io.CopyN(tw, f, fi.Size())
			f.Close()
			return cerr
		})
		_ = tw.Close()
		pw.CloseWithError(err)
	}()
	var errOut tail // from the job's image
	code, err := k.client.execContainer(ctx, k.podName, k8sJobContainerName, []string{"tar", "-xf", "-", "-C", "/workspace"}, pr, io.Discard, &errOut)
	pr.Close()
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("tar extract exit %d: %s", code, strings.TrimSpace(errOut.String()))
	}
	return nil
}

func (k *kubernetesExecutor) Exec(ctx context.Context, script string, out io.Writer) (int, error) {
	return k.client.execContainer(ctx, k.podName, k8sJobContainerName, []string{"sh", "-e", "-c", script}, nil, out, out)
}

const maxSyncBytes = 512 << 20

// Fix syncs files created inside the Pod's /workspace back to the runner's
// local workspace directory so artifact, report, and cache collection work
// transparently without requiring any pipeline changes.
func (k *kubernetesExecutor) Fix(ctx context.Context) {
	if !k.created || k.ws == "" {
		return
	}

	syncCtx, syncCancel := context.WithCancel(ctx)
	defer syncCancel()
	// In a file: several jobs at a time could fill the memory otherwise.
	synced, err := newSpool(maxSyncBytes+(16<<20), syncCancel)
	if err != nil {
		return
	}
	defer synced.remove()
	code, err := k.client.execContainer(syncCtx, k.podName, k8sJobContainerName, []string{"tar", "-cf", "-", "-C", "/workspace", "."}, nil, synced, io.Discard)
	if err != nil || code != 0 {
		return
	}
	files, ok := synced.reader()
	if !ok {
		return
	}
	root, err := os.OpenRoot(k.ws)
	if err != nil {
		return
	}
	defer root.Close()
	restoreWorkspace(root, files)
}

func restoreWorkspace(root *os.Root, files io.Reader) {
	tr := tar.NewReader(files)
	var total int64
	for range defaultMaxDownloadFiles {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			return
		}
		rel := strings.TrimPrefix(stdpath.Clean(hdr.Name), "./")
		if rel == "" || rel == "." || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "..") || strings.ContainsAny(rel, "\\\x00") || !ci.ValidWorkspacePath(rel) {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			_ = createSafeDirs(root, rel)
		case tar.TypeReg:
			if hdr.Size < 0 || hdr.Size > maxSyncBytes-total {
				return
			}
			if err := createSafeDirs(root, stdpath.Dir(rel)); err != nil {
				continue
			}
			// The pod has no access to the local workspace. Replace a
			// tracked regular file without following links or truncating
			// another name for the same inode.
			if fi, err := root.Lstat(rel); err == nil {
				if !fi.Mode().IsRegular() || root.Remove(rel) != nil {
					continue
				}
			}
			f, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644|(fs.FileMode(hdr.Mode)&0o111))
			if err != nil {
				continue
			}
			n, _ := io.CopyN(f, tr, hdr.Size)
			f.Close()
			total += n
		}
	}
}

func (k *kubernetesExecutor) CollectServiceLogs(status string, out io.Writer) {
	for _, s := range k.services {
		mode := s.EffectiveLogs()
		if mode == "never" {
			continue
		}
		if mode == "always" || (mode == "on_failure" && status != "success") {
			k.serviceLog(s, out)
		}
	}
}

func (k *kubernetesExecutor) serviceLog(s ci.Service, out io.Writer) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	logPath := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/log?container=%s&tailLines=50",
		url.PathEscape(k.client.namespace), url.PathEscape(k.podName), url.PathEscape("svc-"+s.Name))
	txt, err := k.client.getText(ctx, logPath)
	if err != nil || strings.TrimSpace(txt) == "" {
		return
	}
	fmt.Fprintf(out, "%s[frg] the last output of service %s:%s\n%s\n", cDim, s.Name, cReset, clipOutput(txt))
}

func (k *kubernetesExecutor) Stop() {
	k.mu.Lock()
	if k.stopped {
		k.mu.Unlock()
		return
	}
	k.stopped = true
	k.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	nsPath := "/api/v1/namespaces/" + url.PathEscape(k.client.namespace)
	if k.created {
		_, _ = k.client.doJSON(ctx, http.MethodDelete, nsPath+"/pods/"+url.PathEscape(k.podName)+"?gracePeriodSeconds=0", nil, nil)
	}
	if k.secretMade {
		_, _ = k.client.doJSON(ctx, http.MethodDelete, nsPath+"/secrets/"+url.PathEscape(k.secretName), nil, nil)
	}
}

// CleanupOrphanK8sResources deletes leftover Pods and Secrets labeled with
// frg.dev/runner=<owner> from a previous crashed runner instance.
func CleanupOrphanK8sResources(ctx context.Context, cfg K8sConfig, owner string) error {
	cl, err := newK8sClient(cfg)
	if err != nil {
		return err
	}
	nsPath := "/api/v1/namespaces/" + url.PathEscape(cl.namespace)
	sel := url.QueryEscape("frg.dev/runner=" + owner)
	var pods struct {
		Items []struct {
			Metadata struct{ Name string } `json:"metadata"`
		} `json:"items"`
	}
	if _, err := cl.doJSON(ctx, http.MethodGet, nsPath+"/pods?labelSelector="+sel, nil, &pods); err == nil {
		for _, p := range pods.Items {
			_, _ = cl.doJSON(ctx, http.MethodDelete, nsPath+"/pods/"+url.PathEscape(p.Metadata.Name)+"?gracePeriodSeconds=0", nil, nil)
		}
	}
	var secrets struct {
		Items []struct {
			Metadata struct{ Name string } `json:"metadata"`
		} `json:"items"`
	}
	if _, err := cl.doJSON(ctx, http.MethodGet, nsPath+"/secrets?labelSelector="+sel, nil, &secrets); err == nil {
		for _, s := range secrets.Items {
			_, _ = cl.doJSON(ctx, http.MethodDelete, nsPath+"/secrets/"+url.PathEscape(s.Metadata.Name), nil, nil)
		}
	}
	return nil
}

func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			total += fi.Size()
		}
		return nil
	})
	return total
}
