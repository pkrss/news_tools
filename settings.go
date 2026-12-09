package main

import "sync"

type Settings struct {
	HumanInteract bool `json:"humanInteract"`
}

type settingsStore struct {
	mu sync.RWMutex
	s  Settings
}

func newSettingsStore() *settingsStore {
	return &settingsStore{s: Settings{HumanInteract: true}}
}

func (st *settingsStore) get() Settings {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.s
}

func (st *settingsStore) set(s Settings) Settings {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.s = s
	return st.s
}

type challengeState struct {
	mu     sync.RWMutex
	active bool
	url    string
	err    string
}

func (c *challengeState) snapshot() map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return map[string]any{
		"active": c.active,
		"url":    c.url,
		"error":  c.err,
	}
}

func (c *challengeState) begin(u string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = true
	c.url = u
	c.err = ""
}

func (c *challengeState) end(errMsg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = false
	c.err = errMsg
}
