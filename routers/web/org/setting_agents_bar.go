// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"cmp"
	"net/http"
	"slices"
	"sync"
	"time"

	"gitea.dev/services/context"
)

// The site-wide bar with the subscription accounts (custom template body_inner_pre.tmpl, in gitea-infra) polls this
// from every page the admin has open, so the answer is small and kept for agentBarTTL.

const agentBarTTL = 30 * time.Second

type agentBarWindow struct {
	Percent int   `json:"percent"`
	Reset   int64 `json:"reset"` // 0: the measured window is over, nothing used since the last measurement is known
}

type agentBarProject struct {
	Repo   string  `json:"repo"`
	Count  int     `json:"count"`
	Issue  int64   `json:"issue"` // only if the project's one run works on a ticket
	Issues []int64 `json:"issues"`
}

type agentBarAccount struct {
	Name       string            `json:"name"`
	State      string            `json:"state"`
	Color      string            `json:"color"`
	FiveHour   *agentBarWindow   `json:"five_hour"`
	Week       *agentBarWindow   `json:"week"`
	Slots      int               `json:"slots"`
	Used       int               `json:"used"`
	Projects   []agentBarProject `json:"projects"`
	MeasuredAt int64             `json:"measured_at"`
}

func barWindow(usage map[string]agentWindow, name string, now int64) *agentBarWindow {
	w, ok := usage[name]
	if !ok {
		return nil
	}
	b := &agentBarWindow{Percent: percent(w, now)}
	if w.ResetsAt > now {
		b.Reset = w.ResetsAt
	}
	return b
}

// barProjects counts an account's runs per repo, most first. Aux runs have no ticket (issue 0).
func barProjects(runs []agentRun) []agentBarProject {
	out := []agentBarProject{}
	for _, r := range runs {
		i := slices.IndexFunc(out, func(p agentBarProject) bool { return p.Repo == r.Repo })
		if i < 0 {
			out = append(out, agentBarProject{Repo: r.Repo, Issues: []int64{}})
			i = len(out) - 1
		}
		out[i].Count++
		if r.Issue > 0 {
			out[i].Issues = append(out[i].Issues, r.Issue)
		}
	}
	for i := range out {
		if out[i].Count == 1 && len(out[i].Issues) == 1 {
			out[i].Issue = out[i].Issues[0]
		}
	}
	slices.SortFunc(out, func(a, b agentBarProject) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Repo, b.Repo))
	})
	return out
}

// barAccounts keeps the subscription accounts; OpenAI-compatible endpoints have no quota to show.
func barAccounts(accounts []agentAccount, now int64) []agentBarAccount {
	out := make([]agentBarAccount, 0, len(accounts))
	for _, a := range accounts {
		if a.Engine != "claude" && a.Engine != "codex" {
			continue
		}
		v := viewAccount(a, now)
		out = append(out, agentBarAccount{
			Name: a.DisplayName, State: v.State, Color: v.StateColor,
			FiveHour: barWindow(a.Usage, "five_hour", now), Week: barWindow(a.Usage, "seven_day", now),
			Slots: a.Slots, Used: len(a.Runs), Projects: barProjects(a.Runs), MeasuredAt: a.UsageAt,
		})
	}
	return out
}

// agentBarCache asks the scheduler once per agentBarTTL, however many pages are open. An error is kept as long.
type agentBarCache struct {
	mu       sync.Mutex
	at       time.Time
	accounts []agentBarAccount
	err      error
}

func (c *agentBarCache) get(now func() time.Time, fetch func() ([]agentBarAccount, error)) ([]agentBarAccount, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.at.IsZero() || now().Sub(c.at) >= agentBarTTL {
		c.accounts, c.err = fetch()
		c.at = now() // after the fetch: one that hung must not be over already when it returns
	}
	return c.accounts, c.err
}

var agentBar agentBarCache

// agentBarClient gives up well before agentClient: nobody waits for the bar (the page's script stops at 10 s)
var agentBarClient = &http.Client{Timeout: 8 * time.Second}

func fetchAgentBar() ([]agentBarAccount, error) {
	var st agentStatus
	if err := callAgentSchedulerWith(agentBarClient, http.MethodGet, "/status", nil, &st); err != nil {
		return nil, err
	}
	return barAccounts(st.Accounts, time.Now().Unix()), nil
}

// AgentAccountsStatus answers the site-wide bar
func AgentAccountsStatus(ctx *context.Context) {
	ctx.Resp.Header().Set("Cache-Control", "no-store")
	accounts, err := agentBar.get(time.Now, fetchAgentBar)
	if err != nil {
		ctx.JSON(http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	ctx.JSON(http.StatusOK, map[string]any{"accounts": accounts})
}
