package forge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// healthchecksDelay keeps a server that fails right after starting, and is
	// restarted over and over, from looking healthy.
	healthchecksDelay   = 10 * time.Second
	healthchecksRetry   = time.Minute // after a ping that didn't arrive
	healthchecksTimeout = 10 * time.Second
)

// HealthchecksLoop tells Healthchecks.io, or a server with the same ping API,
// that this server works until ctx ends. It returns at once if
// healthchecks.ping_url isn't set.
//
// While the server isn't ready (see Ready) it reports a failure with the
// reason. Nothing is sent when it shuts down: a restart within the grace time
// of the check raises no alarm, and a server that stays away does.
func (f *Forge) HealthchecksLoop(ctx context.Context) {
	if f.Cfg.Healthchecks.PingURL == "" {
		return
	}
	interval := time.Duration(f.Cfg.Healthchecks.IntervalSeconds) * time.Second
	f.healthchecksLoop(ctx, healthchecksDelay, interval, min(interval, healthchecksRetry))
}

// newHealthchecksClient returns the client for pings. They are minutes apart,
// so connections aren't kept. Unlike with webhooks only the operator chooses
// the address: private networks and proxies are fine.
func newHealthchecksClient() *http.Client {
	return &http.Client{
		Timeout:       healthchecksTimeout,
		Transport:     &http.Transport{Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (f *Forge) healthchecksLoop(ctx context.Context, delay, interval, retry time.Duration) {
	client := newHealthchecksClient()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		notReady := f.Ready(ctx)
		if ctx.Err() != nil || f.Draining() {
			return
		}
		err := pingHealthchecks(ctx, client, f.Cfg.Healthchecks.PingURL, notReady)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil && !failing:
			f.Log.Warn().Err(err).Msg("healthchecks ping failed; trying again until it works")
		case err == nil && failing:
			f.Log.Info().Msg("healthchecks pings work again")
		}
		failing = err != nil
		if failing {
			timer.Reset(retry)
		} else {
			timer.Reset(interval)
		}
	}
}

// pingHealthchecks sends one ping: a success, or a failure with notReady as
// its reason. Errors don't contain the URL, as whoever knows it can send pings.
func pingHealthchecks(ctx context.Context, client *http.Client, target string, notReady error) error {
	u, err := url.Parse(target)
	if err != nil {
		return errors.New("invalid ping URL")
	}
	body := ""
	if notReady != nil {
		u = u.JoinPath("fail")
		body = notReady.Error()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(body))
	if err != nil {
		return errors.New("invalid ping URL")
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("User-Agent", "frg-healthchecks")
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("the server answered %d", resp.StatusCode)
	}
	// Pings of unknown checks, and ignored ones, are answered with status 200
	// and "OK (not found)" or "OK (rate limited)".
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return err
	}
	if s := strings.TrimSpace(string(b)); strings.HasPrefix(s, "OK (") {
		return fmt.Errorf("the server answered %q", s)
	}
	return nil
}
