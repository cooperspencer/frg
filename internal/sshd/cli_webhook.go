package sshd

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

type webhookCmds struct {
	List       webhookListCmd       `cmd:"" help:"List webhooks with their latest delivery."`
	Add        webhookAddCmd        `cmd:"" help:"Add a webhook; prints its secret once."`
	Edit       webhookEditCmd       `cmd:"" help:"Change a webhook's URL, events, secret or state."`
	Rm         webhookIDCmd         `cmd:"" help:"Remove a webhook and its deliveries."`
	Ping       webhookPingCmd       `cmd:"" help:"Send a ping event."`
	Deliveries webhookDeliveriesCmd `cmd:"" help:"List the latest deliveries, or show one."`
	Redeliver  webhookRedeliverCmd  `cmd:"" help:"Send a delivery again."`
}

// webhookScope resolves a repository or an owner, like secretTarget.
func (c *CLI) webhookScope(arg string) (forge.WebhookScope, error) {
	r, o, err := c.secretTarget(arg)
	return forge.WebhookScope{Repo: r, Owner: o}, err
}

func webhookID(s string) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid webhook id %q (see webhook list)", s)
	}
	return n, nil
}

type webhookListCmd struct {
	Target string `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
}

func (x *webhookListCmd) Run(c *CLI) error {
	sc, err := c.webhookScope(x.Target)
	if err != nil {
		return err
	}
	hs, err := c.F.Webhooks(c.Ctx, c.User, sc)
	if err != nil {
		return err
	}
	if len(hs) == 0 {
		fmt.Fprintln(c.Out, "no webhooks")
		return nil
	}
	w := c.table()
	for _, h := range hs {
		state := "on"
		if !h.Active {
			state = "off"
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", h.ID, h.URL, strings.Join(h.Events, ","), state, lastDelivery(h))
	}
	return w.Flush()
}

func lastDelivery(h *store.Webhook) string {
	switch {
	case h.LastAt.IsZero():
		return "nothing sent yet"
	case h.LastError != "":
		return "FAILED " + ts(h.LastAt) + ": " + h.LastError
	}
	return fmt.Sprintf("delivered %s (%d)", ts(h.LastAt), h.LastCode)
}

type webhookAddCmd struct {
	Events string `default:"push" help:"Comma separated: push, tag, pull_request, issue, comment, pipeline, or all."`
	Secret string `help:"Secret for the signature (- reads stdin; default: a random one)."`
	Off    bool   `help:"Add it turned off."`
	Target string `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization for all its repositories."`
	URL    string `arg:"" name:"url"`
}

func (x *webhookAddCmd) Run(c *CLI) error {
	sc, err := c.webhookScope(x.Target)
	if err != nil {
		return err
	}
	secret, err := c.token(x.Secret)
	if err != nil {
		return err
	}
	h, secret, err := c.F.AddWebhook(c.Ctx, c.User, sc, forge.WebhookOptions{URL: x.URL, Secret: secret, Events: []string{x.Events}, Active: !x.Off})
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "webhook %d added: %s (%s)\n", h.ID, h.URL, strings.Join(h.Events, ","))
	if x.Secret == "" {
		fmt.Fprintf(c.Out, "secret (shown only now): %s\n", secret)
	}
	fmt.Fprintln(c.Out, "deliveries are signed in X-Frg-Signature-256: sha256=HMAC-SHA256(secret, body)")
	return nil
}

type webhookEditCmd struct {
	URL    string `help:"New URL."`
	Events string `help:"New events (comma separated)."`
	Secret string `help:"New secret (- reads stdin)."`
	On     bool   `help:"Turn it on."`
	Off    bool   `help:"Turn it off."`
	Target string `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
	ID     string `arg:"" name:"id" help:"See webhook list."`
}

func (x *webhookEditCmd) Run(c *CLI) error {
	sc, err := c.webhookScope(x.Target)
	if err != nil {
		return err
	}
	id, err := webhookID(x.ID)
	if err != nil {
		return err
	}
	if x.On && x.Off {
		return fmt.Errorf("--on or --off, not both")
	}
	h, err := c.F.Webhook(c.Ctx, c.User, sc, id)
	if err != nil {
		return err
	}
	o := forge.WebhookOptions{URL: h.URL, Events: h.Events, Active: (h.Active || x.On) && !x.Off}
	if x.URL != "" {
		o.URL = x.URL
	}
	if x.Events != "" {
		o.Events = []string{x.Events}
	}
	if o.Secret, err = c.token(x.Secret); err != nil {
		return err
	}
	if err := c.F.UpdateWebhook(c.Ctx, c.User, sc, id, o); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "webhook %d saved\n", id)
	return nil
}

type webhookIDCmd struct {
	Target string `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
	ID     string `arg:"" name:"id" help:"See webhook list."`
}

func (x *webhookIDCmd) Run(c *CLI) error {
	sc, err := c.webhookScope(x.Target)
	if err != nil {
		return err
	}
	id, err := webhookID(x.ID)
	if err != nil {
		return err
	}
	return c.F.RemoveWebhook(c.Ctx, c.User, sc, id)
}

type webhookPingCmd webhookIDCmd

func (x *webhookPingCmd) Run(c *CLI) error {
	sc, err := c.webhookScope(x.Target)
	if err != nil {
		return err
	}
	id, err := webhookID(x.ID)
	if err != nil {
		return err
	}
	n, err := c.F.PingWebhook(c.Ctx, c.User, sc, id)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "ping queued as delivery %d (see: webhook deliveries %s %d %d)\n", n, x.Target, id, n)
	return nil
}

type webhookDeliveriesCmd struct {
	Target   string `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
	ID       string `arg:"" name:"id" help:"See webhook list."`
	Delivery string `arg:"" optional:"" help:"Show this delivery with its payload and response."`
}

func (x *webhookDeliveriesCmd) Run(c *CLI) error {
	sc, err := c.webhookScope(x.Target)
	if err != nil {
		return err
	}
	id, err := webhookID(x.ID)
	if err != nil {
		return err
	}
	if x.Delivery != "" {
		did, err := strconv.ParseInt(x.Delivery, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid delivery %q", x.Delivery)
		}
		d, err := c.F.WebhookDelivery(c.Ctx, c.User, sc, id, did)
		if err != nil {
			return err
		}
		fmt.Fprintf(c.Out, "delivery %d: %s, %s after %d attempt(s)\n", d.ID, d.Event, deliveryState(d), d.Attempts)
		if d.RedeliveryOf != 0 {
			fmt.Fprintf(c.Out, "a redelivery of %d\n", d.RedeliveryOf)
		}
		fmt.Fprintf(c.Out, "\npayload:\n%s\n", d.Payload)
		if d.Response != "" {
			fmt.Fprintf(c.Out, "\nresponse (%d):\n%s\n", d.Code, d.Response)
		}
		return nil
	}
	ds, err := c.F.WebhookDeliveries(c.Ctx, c.User, sc, id)
	if err != nil {
		return err
	}
	if len(ds) == 0 {
		fmt.Fprintln(c.Out, "no deliveries")
		return nil
	}
	w := c.table()
	for _, d := range ds {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%d attempt(s)\n", d.ID, d.Event, ts(d.CreatedAt), deliveryState(d), d.Attempts)
	}
	return w.Flush()
}

func deliveryState(d *store.Delivery) string {
	switch d.Status {
	case store.DeliveryOK:
		return fmt.Sprintf("delivered (%d, %s)", d.Code, d.Duration.Round(time.Millisecond))
	case store.DeliveryFailed:
		return "FAILED: " + d.Error
	}
	if d.Error != "" {
		return "retrying " + ts(d.NextAt) + " (" + d.Error + ")"
	}
	return "waiting"
}

type webhookRedeliverCmd struct {
	Target   string `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
	ID       string `arg:"" name:"id" help:"See webhook list."`
	Delivery string `arg:"" help:"See webhook deliveries."`
}

func (x *webhookRedeliverCmd) Run(c *CLI) error {
	sc, err := c.webhookScope(x.Target)
	if err != nil {
		return err
	}
	id, err := webhookID(x.ID)
	if err != nil {
		return err
	}
	did, err := strconv.ParseInt(x.Delivery, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid delivery %q", x.Delivery)
	}
	n, err := c.F.RedeliverWebhook(c.Ctx, c.User, sc, id, did)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "queued again as delivery %d\n", n)
	return nil
}
