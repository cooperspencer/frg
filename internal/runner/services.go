package runner

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
)

// Service containers (ci.Service) run beside the job's own container on a
// network that only this job uses, so its services are reachable by name from
// the job and from each other, and from no other job. They get the same labels
// and limits as the job's container, so the runner's cleanup after a crash
// finds them, and none of the job's environment or secrets.

// readyPause is the time between two readiness checks.
var readyPause = time.Second

func (d *dockerExecutor) serviceName(s ci.Service) string { return d.name + "-svc-" + s.Name }

// startServices creates the job's network and starts its services.
func (d *dockerExecutor) startServices(ctx context.Context, out io.Writer, limits []string) error {
	if len(d.services) == 0 {
		return nil
	}
	for _, s := range d.services {
		if !ci.ValidServiceName(s.Name) {
			return fmt.Errorf("invalid service name %q", s.Name)
		}
		if !ci.ValidImage(s.Image) {
			return fmt.Errorf("service %s: invalid image %q", s.Name, s.Image)
		}
		if _, multi, err := partitionEnv(s.Env); err != nil || len(multi) > 0 {
			return fmt.Errorf("service %s: invalid environment", s.Name)
		}
	}
	for _, s := range d.services {
		if err := d.pullImage(ctx, out, s.Image); err != nil {
			return fmt.Errorf("service %s: %w", s.Name, err)
		}
	}
	net := d.name + "-net"
	d.jobNet = net // even if this fails
	if b, err := d.cmd(ctx, "network", "create", "--label", "frg.job=1", "--label", ownerLabel+"="+d.owner, net).CombinedOutput(); err != nil {
		return fmt.Errorf("creating the job's network: %v: %s", err, b)
	}
	for _, s := range d.services {
		name := d.serviceName(s)
		args := append([]string{"run", "-d", "--name", name, "--network", net, "--network-alias", s.Name}, limits...)
		if len(s.Env) > 0 {
			path, err := writeEnvFile(s.Env)
			if err != nil {
				return fmt.Errorf("service %s: write env file: %w", s.Name, err)
			}
			defer os.Remove(path)
			args = append(args, "--env-file", path)
		}
		d.svcRun = append(d.svcRun, name)
		if b, err := d.cmd(ctx, append(args, s.Image)...).CombinedOutput(); err != nil {
			return fmt.Errorf("service %s: docker run: %v: %s", s.Name, err, b)
		}
		fmt.Fprintf(out, "%sservice %s started (%s)%s\n", cDim, s.Name, s.Image, cReset)
	}
	return nil
}

// waitServices waits until every service is ready: its ready command
// succeeds, or without one, it is still running.
func (d *dockerExecutor) waitServices(ctx context.Context, out io.Writer) error {
	for _, s := range d.services {
		start := time.Now()
		if err := d.waitService(ctx, s); err != nil {
			d.serviceLog(s, out)
			return fmt.Errorf("service %s: %w", s.Name, err)
		}
		fmt.Fprintf(out, "%sservice %s is ready (%s)%s\n", cDim, s.Name, time.Since(start).Round(100*time.Millisecond), cReset)
	}
	return nil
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
	if s.Ready == "" {
		return running()
	}
	limit := s.ReadyWithin()
	rctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var last string
	for {
		c := d.cmd(rctx, "exec", name, "sh", "-c", s.Ready)
		c.WaitDelay = 5 * time.Second
		b, err := c.CombinedOutput()
		if err == nil {
			return nil
		}
		if msg := strings.TrimSpace(string(b)); msg != "" {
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
		case <-time.After(readyPause):
		}
	}
}

// serviceLog copies the end of a service's output to the job log.
func (d *dockerExecutor) serviceLog(s ci.Service, out io.Writer) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b, err := d.cmd(ctx, "logs", "--tail", "30", d.serviceName(s)).CombinedOutput()
	if err != nil || len(b) == 0 {
		return
	}
	fmt.Fprintf(out, "%s[frg] the last output of service %s:%s\n%s\n", cDim, s.Name, cReset, clipOutput(string(b)))
}

// clipOutput keeps the end of long command output.
func clipOutput(s string) string {
	const max = 4096
	if len(s) > max {
		s = "…" + s[len(s)-max:]
	}
	return s
}
