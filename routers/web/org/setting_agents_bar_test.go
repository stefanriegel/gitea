// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"

	"github.com/stretchr/testify/assert"
)

func TestAgentBarAccounts(t *testing.T) {
	now := int64(1_000_000)
	accounts := []agentAccount{
		{
			ID: "claude-a", Engine: "claude", DisplayName: "Claude A", Enabled: true, LoggedIn: true, Slots: 5, UsageAt: now - 600,
			Usage: map[string]agentWindow{
				"five_hour": {Utilization: 0.42, ResetsAt: now + 60},
				"seven_day": {Utilization: 0.95, ResetsAt: now + 600},
			},
			Runs: []agentRun{{Repo: "riegel/x", Issue: 1}},
		},
		{ID: "deepseek", Engine: "openai", DisplayName: "deepseek", Enabled: true, LoggedIn: true, Slots: 6, Runs: []agentRun{{Repo: "riegel/x", Issue: 2}}},
		{
			ID: "codex-a", Engine: "codex", DisplayName: "Codex A", LoggedIn: true, Slots: 5,
			Usage: map[string]agentWindow{"seven_day": {Utilization: 0.12, ResetsAt: now - 1}}, // window over
		},
		{ID: "hetzner-a", Engine: "openai", DisplayName: "Hetzner Qwen", Enabled: true, LoggedIn: true, Slots: 1},
		{ID: "claude-c", Engine: "claude", DisplayName: "Claude C", Enabled: true, LoggedIn: true, Slots: 5}, // never measured
	}
	bar := barAccounts(accounts, now)
	if !assert.Len(t, bar, 3) {
		return
	}
	a, codex, fresh := bar[0], bar[1], bar[2]

	assert.Equal(t, "Claude A", a.Name)
	assert.Equal(t, &agentBarWindow{Percent: 42, Reset: now + 60}, a.FiveHour)
	assert.Equal(t, &agentBarWindow{Percent: 95, Reset: now + 600}, a.Week)
	assert.Equal(t, 5, a.Slots)
	assert.Equal(t, 1, a.Used)
	assert.Equal(t, now-600, a.MeasuredAt)
	want := viewAccount(accounts[0], now)
	assert.Equal(t, want.State, a.State)
	assert.Equal(t, want.StateColor, a.Color)

	assert.Equal(t, "Codex A", codex.Name)
	assert.Equal(t, "pausiert", codex.State)
	assert.Nil(t, codex.FiveHour)
	assert.Equal(t, &agentBarWindow{Percent: 0, Reset: 0}, codex.Week)

	assert.Equal(t, "Claude C", fresh.Name)
	assert.Nil(t, fresh.FiveHour)
	assert.Nil(t, fresh.Week)
	assert.EqualValues(t, 0, fresh.MeasuredAt)
}

func TestAgentBarProjects(t *testing.T) {
	a := agentAccount{Engine: "claude", Runs: []agentRun{
		{Repo: "riegel/b", Issue: 7},
		{Repo: "riegel/a", Issue: 1},
		{Repo: "riegel/b", Issue: 9},
		{Repo: "riegel/a", Issue: 0}, // aux run: no ticket
		{Repo: "riegel/c", Issue: 3},
		{Repo: "riegel/d", Issue: 0},
	}}
	bar := barAccounts([]agentAccount{a, {Engine: "codex"}}, 1000)
	assert.Equal(t, 6, bar[0].Used)
	assert.Equal(t, []agentBarProject{
		{Repo: "riegel/a", Count: 2, Issue: 0, Issues: []int64{1}},
		{Repo: "riegel/b", Count: 2, Issue: 0, Issues: []int64{7, 9}},
		{Repo: "riegel/c", Count: 1, Issue: 3, Issues: []int64{3}},
		{Repo: "riegel/d", Count: 1, Issue: 0, Issues: []int64{}},
	}, bar[0].Projects)

	raw, err := json.Marshal(bar[1])
	assert.NoError(t, err)
	assert.Contains(t, string(raw), `"projects":[]`)
	assert.Contains(t, string(raw), `"five_hour":null`)
}

func TestAgentBarCache(t *testing.T) {
	calls := 0
	var fail error
	fetch := func() ([]agentBarAccount, error) {
		calls++
		return []agentBarAccount{{Name: "x"}}, fail
	}
	var c agentBarCache
	start := time.Unix(1_000_000, 0)
	at := func(d time.Duration) func() time.Time { return func() time.Time { return start.Add(d) } }

	got, err := c.get(at(0), fetch)
	assert.NoError(t, err)
	assert.Equal(t, "x", got[0].Name)
	_, _ = c.get(at(29*time.Second), fetch)
	assert.Equal(t, 1, calls)

	// an error is kept too: a dead scheduler must not be asked once per page view
	fail = errors.New("down")
	_, err = c.get(at(31*time.Second), fetch)
	assert.Error(t, err)
	_, err = c.get(at(40*time.Second), fetch)
	assert.Error(t, err)
	assert.Equal(t, 2, calls)

	fail = nil
	_, err = c.get(at(62*time.Second), fetch)
	assert.NoError(t, err)
	assert.Equal(t, 3, calls)
}

// a fetch that hung until its timeout is as fresh as its end, not its start: else the next page asks again at once
func TestAgentBarCacheCountsFromTheEndOfAFetch(t *testing.T) {
	calls := 0
	clock := time.Unix(1_000_000, 0)
	fetch := func() ([]agentBarAccount, error) {
		calls++
		clock = clock.Add(40 * time.Second)
		return nil, errors.New("timeout")
	}
	var c agentBarCache
	_, err := c.get(func() time.Time { return clock }, fetch)
	assert.Error(t, err)
	_, err = c.get(func() time.Time { return clock }, fetch)
	assert.Error(t, err)
	assert.Equal(t, 1, calls)
}

func TestAgentBarGivesUpOnASlowScheduler(t *testing.T) {
	done := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-done }))
	defer slow.Close()
	defer close(done)
	cfg, err := setting.NewConfigProviderFromData("[riegel]\nAGENT_SCHEDULER_URL = " + slow.URL + "\nAGENT_SCHEDULER_TOKEN = x\n")
	assert.NoError(t, err)
	defer test.MockVariableValue(&setting.CfgProvider, cfg)()
	defer test.MockVariableValue(&agentBarClient, &http.Client{Timeout: 50 * time.Millisecond})()

	start := time.Now()
	_, err = fetchAgentBar()
	assert.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestAgentBarClientAnswersBeforeTheBrowserGivesUp(t *testing.T) {
	assert.LessOrEqual(t, agentBarClient.Timeout, 8*time.Second) // the template aborts after 10 s
	assert.Positive(t, agentBarClient.Timeout)
}
