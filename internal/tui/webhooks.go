package tui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

func webhookState(st *Styles, h *store.Webhook) string {
	events := strings.Join(h.Events, ", ")
	state := st.StatusOK.Render("on")
	if !h.Active {
		state = st.Faint.Render("off")
	}
	var last string
	switch {
	case h.LastAt.IsZero():
		last = st.Faint.Render("nothing sent yet")
	case h.LastError != "":
		last = st.StatusFail.Render("✗ " + h.LastError)
	default:
		last = st.StatusOK.Render(fmt.Sprintf("✓ %d", h.LastCode)) + st.Faint.Render(" "+ago(h.LastAt))
	}
	return state + st.Faint.Render(" · "+events+" · ") + last
}

// webhookForm adds a webhook (h nil) or edits one.
func webhookForm(ctx *Ctx, sc forge.WebhookScope, h *store.Webhook) Page {
	title, url, events, active := "Add a webhook", "", "push", true
	secretHint := "leave empty for a random one (shown once)"
	if h != nil {
		title, url, events, active = "Webhook "+h.URL, h.URL, strings.Join(h.Events, ", "), h.Active
		secretHint = "leave empty to keep the current one"
	}
	return NewForm(ctx, title, []*Field{
		{Label: "URL", Value: url, Placeholder: "https://example.com/hook", Hint: "receives signed JSON POSTs"},
		{Label: "Events", Value: events, Placeholder: strings.Join(forge.WebhookEvents, ", "), Hint: "comma separated, or all"},
		{Label: "Secret", Secret: true, Placeholder: secretHint},
		{Label: "Active", Checkbox: true, Value: fmt.Sprint(active), Placeholder: "Send events to this URL"},
	}, func(v map[string]string) (tea.Cmd, error) {
		o := forge.WebhookOptions{
			URL:    v["URL"],
			Secret: v["Secret"],
			Events: []string{v["Events"]},
			Active: v["Active"] == "true",
		}
		if h == nil {
			nh, secret, err := ctx.F.AddWebhook(ctx.Ctx, ctx.User, sc, o)
			if err != nil {
				return nil, err
			}
			if o.Secret == "" {
				body := ctx.St.Title.Render("Webhook added: "+nh.URL) + "\n\n" +
					ctx.St.Subtle.Render("Its secret is shown only now.\nDeliveries carry X-Frg-Signature-256: sha256=HMAC-SHA256(secret, body).") +
					"\n\n" + secret + "\n"
				return tea.Sequence(pop, push(NewTextPage(ctx, "webhook secret", body)), toast("webhook added")), nil
			}
			return tea.Sequence(pop, toast("webhook added")), nil
		}
		if err := ctx.F.UpdateWebhook(ctx.Ctx, ctx.User, sc, h.ID, o); err != nil {
			return nil, err
		}
		return tea.Sequence(pop, toast("webhook saved")), nil
	})
}

func deliveryStatus(st *Styles, d *store.Delivery) string {
	switch d.Status {
	case store.DeliveryOK:
		return st.StatusOK.Render(fmt.Sprintf("✓ %d", d.Code)) + st.Faint.Render(" ("+d.Duration.Round(time.Millisecond).String()+")")
	case store.DeliveryFailed:
		return st.StatusFail.Render("✗ " + d.Error)
	}
	if d.Error != "" {
		return st.StatusRun.Render("retrying: " + d.Error)
	}
	return st.StatusWait.Render("waiting")
}

// webhookDeliveriesPage lists the recent deliveries of a webhook.
func webhookDeliveriesPage(ctx *Ctx, sc forge.WebhookScope, h *store.Webhook) Page {
	st, f, c := ctx.St, ctx.F, ctx.Ctx
	t := &Tab{
		Name: "Deliveries",
		List: NewList(st,
			Column{Title: "ID", Width: 6, Right: true},
			Column{Title: "EVENT", Width: 14},
			Column{Title: "STATUS", Flex: 1},
			Column{Title: "TRIES", Width: 6, Right: true},
			Column{Title: "WHEN", Width: 10, Right: true},
		),
	}
	t.List.Empty = "Nothing sent yet. Press g to send a ping."
	t.Header = func() string {
		return " " + st.Bold.Render(h.URL) + st.Faint.Render("   latest 100 deliveries; failed deliveries retry for 24h")
	}
	t.Load = func() []Row {
		ds, _ := f.WebhookDeliveries(c, ctx.User, sc, h.ID)
		var rows []Row
		for _, d := range ds {
			rows = append(rows, Row{
				Cols: []string{
					st.Faint.Render(fmt.Sprint(d.ID)),
					st.Bold.Render(d.Event),
					deliveryStatus(st, d),
					st.Subtle.Render(fmt.Sprint(d.Attempts)),
					st.Faint.Render(ago(d.CreatedAt)),
				},
				Data: d,
			})
		}
		return rows
	}
	t.Keys = []Key{{"enter", "inspect"}, {"R", "redeliver"}, {"g", "ping"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "g":
			return do(func() error {
				_, err := f.PingWebhook(c, ctx.User, sc, h.ID)
				return err
			}, "ping queued", refreshCmd), true
		case "enter":
			if row == nil {
				return nil, false
			}
			d := row.Data.(*store.Delivery)
			full, err := f.WebhookDelivery(c, ctx.User, sc, h.ID, d.ID)
			if err != nil {
				return toastErr(err), true
			}
			return push(webhookDeliveryPage(ctx, sc, h, full)), true
		case "R":
			if row == nil {
				return nil, false
			}
			d := row.Data.(*store.Delivery)
			return do(func() error {
				_, err := f.RedeliverWebhook(c, ctx.User, sc, h.ID, d.ID)
				return err
			}, "redelivery queued", refreshCmd), true
		}
		return nil, false
	}
	return NewTabPage(ctx, "Deliveries · "+h.URL, []*Tab{t})
}

func webhookDeliveryPage(ctx *Ctx, sc forge.WebhookScope, h *store.Webhook, d *store.Delivery) Page {
	st := ctx.St
	var b strings.Builder
	b.WriteString(st.Title.Render(fmt.Sprintf("Delivery #%d · %s", d.ID, d.Event)) + "\n")
	b.WriteString(fmt.Sprintf("%s · %d attempt(s)", deliveryStatus(st, d), d.Attempts))
	if d.RedeliveryOf != 0 {
		b.WriteString(st.Faint.Render(fmt.Sprintf(" · redelivery of #%d", d.RedeliveryOf)))
	}
	b.WriteString("\n\n" + st.Bold.Render("Payload") + "\n" + d.Payload + "\n")
	if d.Response != "" {
		b.WriteString(fmt.Sprintf("\n%s\n%s\n", st.Bold.Render(fmt.Sprintf("Response (%d)", d.Code)), d.Response))
	}
	tp := NewTextPage(ctx, fmt.Sprintf("delivery #%d", d.ID), b.String())
	tp.keys = []Key{{"R", "redeliver"}}
	tp.handle = func(k string) (tea.Cmd, bool) {
		if k != "R" {
			return nil, false
		}
		return do(func() error {
			_, err := ctx.F.RedeliverWebhook(ctx.Ctx, ctx.User, sc, h.ID, d.ID)
			return err
		}, "redelivery queued", refreshCmd), true
	}
	return tp
}
