package runner

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
)

func BenchmarkBuildSecretMasks(b *testing.B) {
	for _, n := range []int{10, 50} {
		b.Run(fmt.Sprintf("secrets=%d", n), func(b *testing.B) {
			secrets := make(map[string]string, n)
			for i := range n {
				secrets[fmt.Sprintf("SECRET_%03d", i)] = fmt.Sprintf("frg_super_secret_token_%03d_xyz/+=&", i)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				_ = ci.BuildSecretMasks(secrets)
			}
		})
	}
}

func BenchmarkRedactLogChunk(b *testing.B) {
	for _, n := range []int{10, 50} {
		b.Run(fmt.Sprintf("secrets=%d", n), func(b *testing.B) {
			secrets := make(map[string]string, n)
			for i := range n {
				secrets[fmt.Sprintf("SECRET_%03d", i)] = fmt.Sprintf("frg_super_secret_token_%03d_xyz", i)
			}
			masks := ci.BuildSecretMasks(secrets)
			var buf bytes.Buffer
			for buf.Len() < 4096 {
				buf.WriteString("2026-12-29T10:00:00Z [build] compiling package github.com/acme/service/cmd/api ...\n")
			}
			buf.WriteString("token=" + secrets["SECRET_000"] + "\n")
			chunk := buf.Bytes()
			b.SetBytes(int64(len(chunk)))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				_ = ci.RedactBytes(chunk, masks)
			}
		})
	}
}

func BenchmarkK8sPodManifestBuild(b *testing.B) {
	nonRoot := true
	uid := int64(1000)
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
			CPURequest:            "250m",
			CPULimit:              "2",
			MemoryRequest:         "256Mi",
			MemoryLimit:           "2Gi",
			EphemeralStorageLimit: "4Gi",
			WorkspaceSizeLimit:    "4Gi",
			RunAsNonRoot:          &nonRoot,
			RunAsUser:             &uid,
			InitContainers: []K8sInitContainer{
				{Name: "prep", Image: "busybox:1.36", Command: []string{"sh", "-c", "mkdir -p /workspace/tmp"}},
			},
		},
		runnerCfg:  Config{Pull: "missing"},
		owner:      "runner-bench",
		podName:    "frg-job-100-1-a1b2c3d4",
		secretName: "frg-job-100-1-a1b2c3d4-env",
		jobID:      100,
		attempt:    1,
		image:      "golang:1.25",
		env:        map[string]string{"CI": "true", "FRG_JOB_ID": "100", "API_SECRET": "s3cr3t-value"},
		timeout:    30 * time.Minute,
		services: []ci.Service{
			{Name: "db", Image: "postgres:16-alpine", Memory: "512m", CPUs: "1", Env: map[string]string{"POSTGRES_PASSWORD": "test"}},
			{Name: "cache", Image: "redis:7-alpine", Memory: "128m", CPUs: "0.5"},
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = k.buildSecretManifest()
		_ = k.buildPodManifest()
	}
}
