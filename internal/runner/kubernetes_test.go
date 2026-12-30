package runner

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/rs/zerolog"
)

func TestServiceSpecEnhanced(t *testing.T) {
	t.Parallel()

	raw := `
jobs:
  integration:
    image: golang:1.25
    services:
      db:
        image: postgres:16-alpine
        aliases: [postgres, pg]
        env:
          POSTGRES_PASSWORD: test
        healthcheck:
          cmd: pg_isready -U postgres
          interval: 2s
          timeout: 45s
        memory: 512m
        cpus: "1"
        logs: always
      cache:
        image: redis:7-alpine
        healthcheck:
          tcp: 6379
        logs: on_failure
      api:
        image: nginx:alpine
        entrypoint: ["/bin/sh"]
        command: ["-c", "nginx -g 'daemon off;'"]
        healthcheck:
          http: http://127.0.0.1:80/healthz
        logs: never
    steps:
      - run: go test ./...
`
	p, err := ci.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	specs := p.Expand("ci")
	if len(specs) != 1 {
		t.Fatalf("got %d specs, want 1", len(specs))
	}
	byName := map[string]ci.Service{}
	for _, s := range specs[0].Services {
		byName[s.Name] = s
	}
	if len(byName) != 3 {
		t.Fatalf("got %d services, want 3", len(byName))
	}
	db := byName["db"]
	cache := byName["cache"]
	api := byName["api"]
	if !slices.Equal(db.Aliases, []string{"postgres", "pg"}) {
		t.Fatalf("aliases = %v", db.Aliases)
	}
	if got := db.EffectiveReadyCommand(); got != "pg_isready -U postgres" {
		t.Fatalf("db ready cmd = %q", got)
	}
	if got := db.ReadyWithin(); got != 45*time.Second {
		t.Fatalf("db ready timeout = %v", got)
	}
	if got := db.ReadyInterval(); got != 2*time.Second {
		t.Fatalf("db ready interval = %v", got)
	}
	if got := db.EffectiveLogs(); got != "always" {
		t.Fatalf("db logs = %q", got)
	}
	if got := cache.EffectiveReadyCommand(); !strings.Contains(got, "6379") {
		t.Fatalf("tcp ready cmd = %q", got)
	}
	if got := api.EffectiveReadyCommand(); !strings.Contains(got, "http://127.0.0.1:80/healthz") {
		t.Fatalf("http ready cmd = %q", got)
	}
	if got := api.EffectiveLogs(); got != "never" {
		t.Fatalf("api logs = %q", got)
	}

	// Negative validation cases.
	bad := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "invalid alias",
			yaml: "jobs:\n  j:\n    image: alpine\n    services:\n      db:\n        image: postgres:16\n        aliases: ['bad alias']\n    steps:\n      - run: echo ok\n",
			want: "alias",
		},
		{
			name: "multiple healthchecks",
			yaml: "jobs:\n  j:\n    image: alpine\n    services:\n      db:\n        image: postgres:16\n        healthcheck:\n          cmd: true\n          tcp: 5432\n    steps:\n      - run: echo ok\n",
			want: "at most one",
		},
		{
			name: "invalid logs mode",
			yaml: "jobs:\n  j:\n    image: alpine\n    services:\n      db:\n        image: postgres:16\n        logs: verbose\n    steps:\n      - run: echo ok\n",
			want: "logs",
		},
		{
			name: "invalid http url",
			yaml: "jobs:\n  j:\n    image: alpine\n    services:\n      db:\n        image: postgres:16\n        healthcheck:\n          http: ftp://localhost/x\n    steps:\n      - run: echo ok\n",
			want: "http://",
		},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ci.Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestPodmanRootlessAndSELinuxArgs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logFile := filepath.Join(dir, "podman.log")
	fakeBin := filepath.Join(dir, "podman")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
if [ "$1" = "logs" ]; then
  echo "postgres ready for connections"
fi
exit 0
`, logFile)
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(dir, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}

	d := &dockerExecutor{
		bin:            fakeBin,
		name:           "frg-test-job",
		owner:          "runner-test",
		image:          "alpine:3.20",
		ws:             ws,
		pull:           "missing",
		rootless:       true,
		selinuxRelabel: true,
		env:            map[string]string{"FOO": "bar"},
		services: []ci.Service{
			{
				Name:       "db",
				Image:      "postgres:16-alpine",
				Aliases:    []string{"postgres"},
				Entrypoint: []string{"docker-entrypoint.sh"},
				Command:    []string{"postgres"},
				Memory:     "256m",
				CPUs:       "1",
				Logs:       "always",
				HealthCheck: &ci.ServiceHealthCheck{
					Cmd:      "true",
					Interval: "10ms",
					Timeout:  "5s",
				},
			},
		},
	}

	var out bytes.Buffer
	if err := d.Start(context.Background(), &out); err != nil {
		t.Fatalf("Start: %v\noutput:\n%s", err, out.String())
	}
	d.Fix(context.Background())
	d.CollectServiceLogs("success", &out)
	d.Stop()

	invocationsBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	invocations := string(invocationsBytes)

	if !strings.Contains(invocations, "--userns=keep-id") {
		t.Fatalf("expected --userns=keep-id in rootless podman run:\n%s", invocations)
	}
	if !strings.Contains(invocations, ws+":/workspace:Z") {
		t.Fatalf("expected :Z SELinux mount suffix:\n%s", invocations)
	}
	if strings.Contains(invocations, "chown") {
		t.Fatalf("rootless Fix() should skip chown, got:\n%s", invocations)
	}
	if !strings.Contains(invocations, "--network-alias postgres") {
		t.Fatalf("expected service --network-alias postgres:\n%s", invocations)
	}
	if !strings.Contains(invocations, "--entrypoint docker-entrypoint.sh") {
		t.Fatalf("expected service --entrypoint:\n%s", invocations)
	}
	if !strings.Contains(invocations, "--memory 256m") || !strings.Contains(invocations, "--cpus 1") {
		t.Fatalf("expected service memory/cpu limits:\n%s", invocations)
	}
	if !strings.Contains(out.String(), "postgres ready for connections") {
		t.Fatalf("expected collected service logs in output:\n%s", out.String())
	}
}

func TestKubernetesExecutorManifest(t *testing.T) {
	t.Parallel()

	nonRoot := true
	uid := int64(1000)
	gid := int64(1000)
	fsGroup := int64(1000)
	k := &kubernetesExecutor{
		client: &k8sClient{namespace: "frg-ci"},
		cfg: K8sConfig{
			Namespace:        "frg-ci",
			ServiceAccount:   "frg-job",
			ImagePullSecrets: []string{"regcred"},
			NodeSelector:     map[string]string{"kubernetes.io/arch": "arm64"},
			Tolerations: []K8sToleration{
				{Key: "workload", Operator: "Equal", Value: "ci", Effect: "NoSchedule"},
			},
			Affinity: map[string]any{
				"nodeAffinity": map[string]any{},
			},
			CPURequest:            "250m",
			CPULimit:              "2",
			MemoryRequest:         "256Mi",
			MemoryLimit:           "2Gi",
			EphemeralStorageLimit: "4Gi",
			WorkspaceSizeLimit:    "4Gi",
			RunAsNonRoot:          &nonRoot,
			RunAsUser:             &uid,
			RunAsGroup:            &gid,
			FSGroup:               &fsGroup,
			InitContainers: []K8sInitContainer{
				{Name: "prep", Image: "busybox:1.36", Command: []string{"sh", "-c", "mkdir -p /workspace/tmp"}},
			},
		},
		runnerCfg:  Config{Pull: "missing"},
		owner:      "runner-123",
		podName:    "frg-job-42-1-abcd",
		secretName: "frg-job-42-1-abcd-env",
		jobID:      42,
		attempt:    1,
		image:      "golang:1.25",
		env:        map[string]string{"SECRET_TOKEN": "supersecret"},
		timeout:    15 * time.Minute,
		services: []ci.Service{
			{
				Name:    "db",
				Image:   "postgres:16-alpine",
				Env:     map[string]string{"POSTGRES_PASSWORD": "test"},
				Memory:  "512m",
				CPUs:    "1",
				Command: []string{"postgres", "-c", "fsync=off"},
			},
		},
	}

	sec := k.buildSecretManifest()
	secData := sec["stringData"].(map[string]string)
	if secData["SECRET_TOKEN"] != "supersecret" {
		t.Fatalf("secret missing SECRET_TOKEN")
	}

	pod := k.buildPodManifest()
	rawPod, _ := json.Marshal(pod)
	podJSON := string(rawPod)
	// Secret values must NEVER appear inline in the Pod manifest.
	if strings.Contains(podJSON, "supersecret") {
		t.Fatalf("pod manifest leaked secret value: %s", podJSON)
	}
	spec := pod["spec"].(map[string]any)
	if spec["automountServiceAccountToken"] != false {
		t.Fatalf("automountServiceAccountToken = %v, want false", spec["automountServiceAccountToken"])
	}
	if spec["serviceAccountName"] != "frg-job" {
		t.Fatalf("serviceAccountName = %v", spec["serviceAccountName"])
	}
	if spec["restartPolicy"] != "Never" {
		t.Fatalf("restartPolicy = %v", spec["restartPolicy"])
	}
	containers := spec["containers"].([]map[string]any)
	if len(containers) != 2 {
		t.Fatalf("got %d containers (job + 1 service), want 2", len(containers))
	}
	if containers[0]["name"] != "job" || containers[1]["name"] != "svc-db" {
		t.Fatalf("container names = %v, %v", containers[0]["name"], containers[1]["name"])
	}
	if containers[0]["imagePullPolicy"] != "IfNotPresent" {
		t.Fatalf("pullPolicy = %v", containers[0]["imagePullPolicy"])
	}
	initCs := spec["initContainers"].([]map[string]any)
	if len(initCs) != 1 || initCs[0]["name"] != "prep" {
		t.Fatalf("initContainers = %v", initCs)
	}
	if !strings.Contains(podJSON, `"RuntimeDefault"`) || !strings.Contains(podJSON, `"allowPrivilegeEscalation":false`) {
		t.Fatalf("pod missing hardened securityContext: %s", podJSON)
	}
	if !strings.Contains(podJSON, `"regcred"`) || !strings.Contains(podJSON, `"kubernetes.io/arch":"arm64"`) {
		t.Fatalf("pod missing imagePullSecrets or nodeSelector: %s", podJSON)
	}
}

// mockK8sServer implements the minimal Kubernetes REST + RFC 6455 WebSocket
// exec API surface used by kubernetesExecutor.
type mockK8sServer struct {
	mu             sync.Mutex
	secrets        map[string]map[string]any
	pods           map[string]map[string]any
	deletedPods    []string
	deletedSecrets []string
	execLog        []string
	srv            *httptest.Server
}

func newMockK8sServer(t *testing.T) *mockK8sServer {
	t.Helper()
	m := &mockK8sServer{
		secrets: map[string]map[string]any{},
		pods:    map[string]map[string]any{},
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockK8sServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-k8s-token" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	p := r.URL.Path
	switch {
	case strings.HasSuffix(p, "/secrets") && r.Method == http.MethodPost:
		var obj map[string]any
		_ = json.NewDecoder(r.Body).Decode(&obj)
		name := obj["metadata"].(map[string]any)["name"].(string)
		m.mu.Lock()
		m.secrets[name] = obj
		m.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(obj)

	case strings.HasSuffix(p, "/secrets") && r.Method == http.MethodGet:
		m.mu.Lock()
		items := make([]map[string]any, 0, len(m.secrets))
		for _, s := range m.secrets {
			items = append(items, s)
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})

	case strings.Contains(p, "/secrets/") && r.Method == http.MethodDelete:
		name := p[strings.LastIndex(p, "/")+1:]
		m.mu.Lock()
		delete(m.secrets, name)
		m.deletedSecrets = append(m.deletedSecrets, name)
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)

	case strings.HasSuffix(p, "/pods") && r.Method == http.MethodPost:
		var obj map[string]any
		_ = json.NewDecoder(r.Body).Decode(&obj)
		name := obj["metadata"].(map[string]any)["name"].(string)
		m.mu.Lock()
		m.pods[name] = obj
		m.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(obj)

	case strings.HasSuffix(p, "/pods") && r.Method == http.MethodGet:
		m.mu.Lock()
		items := make([]map[string]any, 0, len(m.pods))
		for _, pod := range m.pods {
			items = append(items, pod)
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})

	case strings.HasSuffix(p, "/exec"):
		m.handleExecWS(w, r)

	case strings.HasSuffix(p, "/log"):
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "service db mock log line\n")

	case strings.Contains(p, "/pods/") && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": map[string]any{
				"phase": "Running",
				"containerStatuses": []map[string]any{
					{"name": "job", "ready": true},
					{"name": "svc-db", "ready": true},
				},
			},
		})

	case strings.Contains(p, "/pods/") && r.Method == http.MethodDelete:
		name := p[strings.LastIndex(p, "/")+1:]
		m.mu.Lock()
		delete(m.pods, name)
		m.deletedPods = append(m.deletedPods, name)
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)

	default:
		http.NotFound(w, r)
	}
}

func (m *mockK8sServer) handleExecWS(w http.ResponseWriter, r *http.Request) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	key := r.Header.Get("Sec-WebSocket-Key")
	accept := wsAcceptKey(key)
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\nSec-WebSocket-Protocol: v5.channel.k8s.io\r\n\r\n", accept)
	_ = rw.Flush()

	container := r.URL.Query().Get("container")
	cmds := r.URL.Query()["command"]
	cmdLine := strings.Join(cmds, " ")

	var stdinBuf bytes.Buffer
	if r.URL.Query().Get("stdin") == "true" {
		// Read masked client frames until channel 255 close-stdin or EOF.
		for {
			op, payload, err := readMockClientFrame(rw.Reader)
			if err != nil || op == 0x8 {
				break
			}
			if len(payload) > 0 && payload[0] == 255 {
				break
			}
			if len(payload) > 1 && payload[0] == 0 {
				stdinBuf.Write(payload[1:])
			}
		}
	}

	m.mu.Lock()
	m.execLog = append(m.execLog, container+":"+cmdLine)
	m.mu.Unlock()

	sendFrame := func(op byte, data []byte) {
		var hdr [10]byte
		hdr[0] = 0x80 | op
		n := 2
		switch {
		case len(data) <= 125:
			hdr[1] = byte(len(data))
		case len(data) <= 65535:
			hdr[1] = 126
			binary.BigEndian.PutUint16(hdr[2:4], uint16(len(data)))
			n = 4
		default:
			hdr[1] = 127
			binary.BigEndian.PutUint64(hdr[2:10], uint64(len(data)))
			n = 10
		}
		_, _ = conn.Write(hdr[:n])
		if len(data) > 0 {
			_, _ = conn.Write(data)
		}
	}

	exitStatus := map[string]any{"status": "Success"}
	switch {
	case strings.Contains(cmdLine, "tar -cf -"):
		// Simulate Fix() pulling a generated artifact file back from the pod.
		var tb bytes.Buffer
		tw := tar.NewWriter(&tb)
		body := []byte("built-in-k8s-pod")
		_ = tw.WriteHeader(&tar.Header{Name: "dist/out.txt", Mode: 0o644, Size: int64(len(body))})
		_, _ = tw.Write(body)
		_ = tw.Close()
		sendFrame(0x2, append([]byte{1}, tb.Bytes()...))

	case strings.Contains(cmdLine, "exit 7"):
		sendFrame(0x2, append([]byte{2}, []byte("boom stderr\n")...))
		exitStatus = map[string]any{
			"status": "Failure",
			"reason": "NonZeroExitCode",
			"details": map[string]any{
				"causes": []map[string]any{{"reason": "ExitCode", "message": "7"}},
			},
		}

	case strings.Contains(cmdLine, "echo hello-k8s"):
		sendFrame(0x2, append([]byte{1}, []byte("hello-k8s\n")...))
	}

	statusBytes, _ := json.Marshal(exitStatus)
	sendFrame(0x2, append([]byte{3}, statusBytes...))
	sendFrame(0x8, nil)
}

func readMockClientFrame(r *bufio.Reader) (byte, []byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	op := h[0] & 0x0F
	masked := (h[1] & 0x80) != 0
	length := uint64(h[1] & 0x7F)
	switch length {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(b[:])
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
	return op, payload, nil
}

func TestKubernetesExecutorLifecycle(t *testing.T) {
	t.Parallel()

	mock := newMockK8sServer(t)
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("hello repo"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := &Runner{
		cfg: Config{
			Executor: "kubernetes",
			Kubernetes: K8sConfig{
				APIServer:    mock.srv.URL,
				Token:        "test-k8s-token",
				Namespace:    "frg-ci",
				PollInterval: 5 * time.Millisecond,
			},
		},
		log: zerolog.Nop(),
	}
	p := &ci.JobPayload{
		JobID:   99,
		Attempt: 1,
		Spec: ci.JobSpec{
			Image: "golang:1.25",
			Services: []ci.Service{
				{
					Name:  "db",
					Image: "postgres:16-alpine",
					Logs:  "always",
					HealthCheck: &ci.ServiceHealthCheck{
						Cmd:      "pg_isready",
						Interval: "10ms",
						Timeout:  "2s",
					},
				},
			},
		},
	}

	kx, err := r.kubernetesExecutor(p, ws, map[string]string{"CI": "true"})
	if err != nil {
		t.Fatalf("kubernetesExecutor: %v", err)
	}

	var out bytes.Buffer
	if err := kx.Start(context.Background(), &out); err != nil {
		t.Fatalf("Start: %v\noutput:\n%s", err, out.String())
	}

	code, err := kx.Exec(context.Background(), "echo hello-k8s", &out)
	if err != nil || code != 0 {
		t.Fatalf("Exec ok: code=%d err=%v", code, err)
	}
	if !strings.Contains(out.String(), "hello-k8s") {
		t.Fatalf("expected hello-k8s in output: %q", out.String())
	}

	code, err = kx.Exec(context.Background(), "exit 7", &out)
	if err != nil || code != 7 {
		t.Fatalf("Exec fail: code=%d err=%v (want 7, nil)", code, err)
	}
	if !strings.Contains(out.String(), "boom stderr") {
		t.Fatalf("expected boom stderr in output: %q", out.String())
	}

	kx.Fix(context.Background())
	gotArtifact, err := os.ReadFile(filepath.Join(ws, "dist", "out.txt"))
	if err != nil || string(gotArtifact) != "built-in-k8s-pod" {
		t.Fatalf("Fix workspace sync failed: data=%q err=%v", string(gotArtifact), err)
	}

	kx.CollectServiceLogs("failure", &out)
	if !strings.Contains(out.String(), "service db mock log line") {
		t.Fatalf("expected service log in output:\n%s", out.String())
	}

	kx.Stop()
	mock.mu.Lock()
	delPods := slices.Clone(mock.deletedPods)
	delSecrets := slices.Clone(mock.deletedSecrets)
	mock.mu.Unlock()
	if !slices.Contains(delPods, kx.podName) || !slices.Contains(delSecrets, kx.secretName) {
		t.Fatalf("Stop did not delete pod (%v) and secret (%v)", delPods, delSecrets)
	}

	// Verify orphan resource reaper cleans up leftover pods and secrets.
	mock.mu.Lock()
	mock.pods["orphan-pod"] = map[string]any{"metadata": map[string]any{"name": "orphan-pod"}}
	mock.secrets["orphan-sec"] = map[string]any{"metadata": map[string]any{"name": "orphan-sec"}}
	mock.mu.Unlock()
	if err := CleanupOrphanK8sResources(context.Background(), r.cfg.Kubernetes, "runner-dead"); err != nil {
		t.Fatalf("CleanupOrphanK8sResources: %v", err)
	}
	mock.mu.Lock()
	remPods, remSecs := len(mock.pods), len(mock.secrets)
	mock.mu.Unlock()
	if remPods != 0 || remSecs != 0 {
		t.Fatalf("orphan cleanup left pods=%d secrets=%d", remPods, remSecs)
	}
}
