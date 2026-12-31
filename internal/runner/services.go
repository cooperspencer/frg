package runner

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
)

// Service containers (ci.Service) run beside the job's own container on a
// network that only this job uses, so its services are reachable by name and
// any configured aliases from the job and from each other, and from no other
// job. They get the same labels and limits as the job's container, so the
// runner's cleanup after a crash finds them, and none of the job's environment
// or secrets.

// readyPause is the time between two readiness checks when no custom interval is set.
var readyPause = time.Second

func (d *dockerExecutor) serviceName(s ci.Service) string { return d.name + "-svc-" + s.Name }

// startServices creates the job's network, pulls service images (in parallel
// when multiple services exist), and starts all service containers.
func (d *dockerExecutor) startServices(ctx context.Context, out io.Writer, limits []string) error {
	if len(d.services) == 0 {
		return nil
	}
	for _, s := range d.services {
		if !ci.ValidServiceName(s.Name) {
			return fmt.Errorf("invalid service name %q", s.Name)
		}
		for _, al := range s.Aliases {
			if !ci.ValidServiceName(al) {
				return fmt.Errorf("service %s: invalid alias %q", s.Name, al)
			}
		}
		if !ci.ValidImage(s.Image) {
			return fmt.Errorf("service %s: invalid image %q", s.Name, s.Image)
		}
		if _, multi, err := partitionEnv(s.Env); err != nil || len(multi) > 0 {
			return fmt.Errorf("service %s: invalid environment", s.Name)
		}
	}
	// Pull distinct service images with bounded concurrency.
	if len(d.services) == 1 {
		if err := d.pullImage(ctx, out, d.services[0].Image); err != nil {
			return fmt.Errorf("service %s: %w", d.services[0].Name, err)
		}
	} else {
		var pullMu sync.Mutex
		var wg sync.WaitGroup
		var firstErr error
		seen := map[string]bool{}
		sem := make(chan struct{}, 3)
		for _, s := range d.services {
			if seen[s.Image] {
				continue
			}
			seen[s.Image] = true
			wg.Add(1)
			sem <- struct{}{}
			go func(svc ci.Service) {
				defer wg.Done()
				defer func() { <-sem }()
				if err := d.pullImage(ctx, out, svc.Image); err != nil {
					pullMu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("service %s: %w", svc.Name, err)
					}
					pullMu.Unlock()
				}
			}(s)
		}
		wg.Wait()
		if firstErr != nil {
			return firstErr
		}
	}

	net := d.name + "-net"
	d.jobNet = net // even if this fails
	if b, err := d.cmd(ctx, "network", "create", "--label", "frg.job=1", "--label", ownerLabel+"="+d.owner, net).CombinedOutput(); err != nil {
		return fmt.Errorf("creating the job's network: %v: %s", err, b)
	}
	for _, s := range d.services {
		name := d.serviceName(s)
		args := []string{"run", "-d", "--name", name, "--network", net, "--network-alias", s.Name}
		for _, al := range s.Aliases {
			if al != s.Name {
				args = append(args, "--network-alias", al)
			}
		}
		args = append(args, limits...)
		if d.memory == "" && s.Memory != "" {
			args = append(args, "--memory", s.Memory)
		}
		if d.cpus == "" && s.CPUs != "" {
			args = append(args, "--cpus", s.CPUs)
		}
		if len(s.Entrypoint) > 0 {
			args = append(args, "--entrypoint", s.Entrypoint[0])
		}
		if len(s.Env) > 0 {
			path, err := writeEnvFile(s.Env)
			if err != nil {
				return fmt.Errorf("service %s: write env file: %w", s.Name, err)
			}
			defer os.Remove(path)
			args = append(args, "--env-file", path)
		}
		args = append(args, s.Image)
		if len(s.Entrypoint) > 1 {
			args = append(args, s.Entrypoint[1:]...)
		}
		if len(s.Command) > 0 {
			args = append(args, s.Command...)
		}
		d.svcRun = append(d.svcRun, name)
		if b, err := d.cmd(ctx, args...).CombinedOutput(); err != nil {
			return fmt.Errorf("service %s: docker run: %v: %s", s.Name, err, b)
		}
		aliasNote := ""
		if len(s.Aliases) > 0 {
			aliasNote = ", aliases " + strings.Join(s.Aliases, ", ")
		}
		fmt.Fprintf(out, "%sservice %s started (%s%s)%s\n", cDim, s.Name, s.Image, aliasNote, cReset)
	}
	return nil
}

// waitServices waits until every service is ready (in parallel when multiple
// services exist): its ready/healthcheck probe succeeds, or without one, it is
// still running.
func (d *dockerExecutor) waitServices(ctx context.Context, out io.Writer) error {
	if len(d.services) == 0 {
		return nil
	}
	if len(d.services) == 1 {
		s := d.services[0]
		start := time.Now()
		if err := d.waitService(ctx, s); err != nil {
			d.serviceLog(s, out)
			return fmt.Errorf("service %s: %w", s.Name, err)
		}
		fmt.Fprintf(out, "%sservice %s is ready (%s)%s\n", cDim, s.Name, time.Since(start).Round(100*time.Millisecond), cReset)
		return nil
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var firstErr error
	for _, s := range d.services {
		wg.Add(1)
		go func(svc ci.Service) {
			defer wg.Done()
			start := time.Now()
			if err := d.waitService(ctx, svc); err != nil {
				mu.Lock()
				d.serviceLog(svc, out)
				if firstErr == nil {
					firstErr = fmt.Errorf("service %s: %w", svc.Name, err)
				}
				mu.Unlock()
				return
			}
			mu.Lock()
			fmt.Fprintf(out, "%sservice %s is ready (%s)%s\n", cDim, svc.Name, time.Since(start).Round(100*time.Millisecond), cReset)
			mu.Unlock()
		}(s)
	}
	wg.Wait()
	return firstErr
}

func (d *dockerExecutor) waitService(ctx context.Context, s ci.Service) error {
	name := d.serviceName(s)
	running := func() error {
		b, err := d.cmd(ctx, "inspect", "-f", "{{.State.Running}}", name).Output()
		if err != nil {
			return fmt.Errorf("inspect: %w", err)
		}
		if strings.TrimSpace(string(b)) != "true" {
			return fmt.Errorf("it stopped")
		}
		return nil
	}
	probeCmd := s.EffectiveReadyCommand()
	if probeCmd == "" {
		return running()
	}
	limit := s.ReadyWithin()
	pause := readyPause
	if s.HealthCheck != nil && s.HealthCheck.Interval != "" {
		pause = s.ReadyInterval()
	}
	rctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var last string
	for {
		c := d.cmd(rctx, "exec", name, "sh", "-c", probeCmd)
		c.WaitDelay = 5 * time.Second
		var b tail // it says what it wants
		c.Stdout, c.Stderr = &b, &b
		if c.Run() == nil {
			return nil
		}
		if msg := strings.TrimSpace(b.String()); msg != "" {
			last = msg
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := running(); err != nil {
			return err
		}
		select {
		case <-rctx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if last != "" {
				return fmt.Errorf("not ready after %s: %s", limit, clipOutput(last))
			}
			return fmt.Errorf("not ready after %s", limit)
		case <-time.After(pause):
		}
	}
}

// CollectServiceLogs captures service container logs according to each
// service's Logs policy ("always", "on_failure", or "never").
func (d *dockerExecutor) CollectServiceLogs(status string, out io.Writer) {
	for _, s := range d.services {
		mode := s.EffectiveLogs()
		if mode == "never" {
			continue
		}
		if mode == "always" || (mode == "on_failure" && status != "success") {
			d.serviceLog(s, out)
		}
	}
}

// serviceLog copies the end of a service's output to the job log.
func (d *dockerExecutor) serviceLog(s ci.Service, out io.Writer) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var b tail // lines can be of any length
	c := d.cmd(ctx, "logs", "--tail", "50", d.serviceName(s))
	c.Stdout, c.Stderr = &b, &b
	if c.Run() != nil || len(b.b) == 0 {
		return
	}
	fmt.Fprintf(out, "%s[frg] the last output of service %s:%s\n%s\n", cDim, s.Name, cReset, clipOutput(b.String()))
}

// clipOutput keeps the end of long command output.
func clipOutput(s string) string {
	const max = 4096
	if len(s) > max {
		s = "…" + s[len(s)-max:]
	}
	return s
}
