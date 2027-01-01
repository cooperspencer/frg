package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	CleanupAlways    = "always"
	CleanupOnSuccess = "on_success"
	CleanupNever     = "never"
)

// FileConfig is the optional YAML configuration file format for `frg runner --config`.
type FileConfig struct {
	Server           string    `yaml:"server"`
	Token            string    `yaml:"token"`
	TokenFile        string    `yaml:"token_file"`
	Labels           []string  `yaml:"labels"`
	Concurrency      int       `yaml:"concurrency"`
	WorkDir          string    `yaml:"workdir"`
	CacheDir         string    `yaml:"cache_dir"`
	CacheMaxMB       *int      `yaml:"cache_max_mb"`
	CacheMaxEntryMB  *int      `yaml:"cache_max_entry_mb"`
	Executor         string    `yaml:"executor"` // docker | podman | shell | kubernetes
	Docker           string    `yaml:"docker"`
	Registry         string    `yaml:"registry"`
	DockerSocket     string    `yaml:"docker_socket"`
	Network          string    `yaml:"network"`
	Memory           string    `yaml:"memory"`
	CPUs             string    `yaml:"cpus"`
	PidsLimit        int       `yaml:"pids_limit"`
	StorageLimitMB   int       `yaml:"storage_limit_mb"`
	SELinuxRelabel   bool      `yaml:"selinux_relabel"`
	CapDrop          []string  `yaml:"cap_drop"`
	CapAdd           []string  `yaml:"cap_add"`
	Pull             string    `yaml:"pull"`
	MaxDownloadMB    int       `yaml:"max_download_mb"`
	MaxDownloadFiles int       `yaml:"max_download_files"`
	DrainTimeout     string    `yaml:"drain_timeout"`
	WorkspaceCleanup string    `yaml:"workspace_cleanup"` // always | on_success | never
	Kubernetes       K8sConfig `yaml:"kubernetes"`
}

// K8sConfig holds configuration for the Kubernetes executor.
type K8sConfig struct {
	APIServer                  string             `yaml:"api_server"`
	Token                      string             `yaml:"token"`
	TokenFile                  string             `yaml:"token_file"`
	CAFile                     string             `yaml:"ca_file"`
	InsecureSkipVerify         bool               `yaml:"insecure_skip_verify"`
	Namespace                  string             `yaml:"namespace"`
	ServiceAccount             string             `yaml:"service_account"`
	AutomountServiceAccountTok *bool              `yaml:"automount_service_account_token"`
	ImagePullSecrets           []string           `yaml:"image_pull_secrets"`
	ImagePullPolicy            string             `yaml:"image_pull_policy"`
	NodeSelector               map[string]string  `yaml:"node_selector"`
	Tolerations                []K8sToleration    `yaml:"tolerations"`
	Affinity                   map[string]any     `yaml:"affinity"`
	CPURequest                 string             `yaml:"cpu_request"`
	CPULimit                   string             `yaml:"cpu_limit"`
	MemoryRequest              string             `yaml:"memory_request"`
	MemoryLimit                string             `yaml:"memory_limit"`
	EphemeralStorageRequest    string             `yaml:"ephemeral_storage_request"`
	EphemeralStorageLimit      string             `yaml:"ephemeral_storage_limit"`
	WorkspaceSizeLimit         string             `yaml:"workspace_size_limit"`
	RunAsNonRoot               *bool              `yaml:"run_as_non_root"`
	RunAsUser                  *int64             `yaml:"run_as_user"`
	RunAsGroup                 *int64             `yaml:"run_as_group"`
	FSGroup                    *int64             `yaml:"fs_group"`
	SeccompProfile             string             `yaml:"seccomp_profile"`
	InitContainers             []K8sInitContainer `yaml:"init_containers"`
	PollInterval               time.Duration      `yaml:"-"`
}

// K8sToleration matches a Kubernetes Pod Toleration.
type K8sToleration struct {
	Key               string `yaml:"key" json:"key,omitempty"`
	Operator          string `yaml:"operator" json:"operator,omitempty"`
	Value             string `yaml:"value" json:"value,omitempty"`
	Effect            string `yaml:"effect" json:"effect,omitempty"`
	TolerationSeconds *int64 `yaml:"toleration_seconds" json:"tolerationSeconds,omitempty"`
}

// K8sInitContainer defines an optional init container added to ephemeral job pods.
type K8sInitContainer struct {
	Name    string   `yaml:"name" json:"name"`
	Image   string   `yaml:"image" json:"image"`
	Command []string `yaml:"command" json:"command,omitempty"`
	Args    []string `yaml:"args" json:"args,omitempty"`
}

// LoadConfigFile parses a runner YAML configuration file (rejecting unknown fields).
func LoadConfigFile(path string) (*FileConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("runner config %s: %w", path, err)
	}
	var fc FileConfig
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&fc); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("runner config %s: %w", path, err)
	}
	return &fc, nil
}

// LoadTokenFile reads a runner bearer token from path (mode checked for non-empty).
func LoadTokenFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("token file %s: %w", path, err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("token file %s is empty", path)
	}
	return tok, nil
}

// RegisterResult is returned by Register after redeeming a registration token.
type RegisterResult struct {
	Name      string   `json:"name"`
	Token     string   `json:"token"`
	Scope     string   `json:"scope"`
	Protected bool     `json:"protected"`
	Labels    []string `json:"labels"`
}

// Register exchanges a short-lived registration token (fgrreg_...) for a
// dedicated runner bearer token (fgr_...) via POST /api/v1/runner/register.
func Register(ctx context.Context, server, regToken, name string, labels []string) (*RegisterResult, error) {
	server = strings.TrimRight(strings.TrimSpace(server), "/")
	if server == "" || strings.TrimSpace(regToken) == "" || strings.TrimSpace(name) == "" {
		return nil, errors.New("server, registration token, and runner name are required")
	}
	body, err := json.Marshal(map[string]any{
		"registration_token": strings.TrimSpace(regToken),
		"name":               strings.TrimSpace(name),
		"labels":             labels,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server+"/api/v1/runner/register", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(regToken))
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("register runner: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var out RegisterResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil {
		return nil, err
	}
	if out.Token == "" {
		return nil, errors.New("server returned empty runner token")
	}
	return &out, nil
}
