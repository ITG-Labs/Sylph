package monitor

import (
	"encoding/json"
	"sort"
	"strings"
	"time"
)

const (
	KindProblem  = "problem"
	KindResolved = "resolved"

	coreDownDelaySec = 120
	delaySlack       = 5 * time.Second
)

type Alert struct {
	Kind      string
	Problem   Problem
	FirstSeen time.Time
	prev      int
}

type entry struct {
	FirstSeen time.Time `json:"first_seen"`
	SentLevel int       `json:"sent_level"`
	Problem   Problem   `json:"problem"`
	Resolving bool      `json:"resolving,omitempty"`
}

type Tracker struct {
	entries map[string]*entry
	strict  bool
}

func NewTracker() *Tracker {
	return &Tracker{entries: map[string]*entry{}}
}

func (t *Tracker) key(p Problem) string {
	if t.strict {
		return p.Category + "\x00" + p.Key
	}
	return p.Key
}

func (t *Tracker) Step(now time.Time, problems []Problem) []Alert {
	present := map[string]bool{}
	var held []string
	var alerts []Alert
	for _, p := range problems {
		present[t.key(p)] = true
		if p.Suppresses != "" {
			held = append(held, p.Suppresses)
		}
		alerts = append(alerts, t.observe(now, p)...)
	}
	var gone []string
	for key, item := range t.entries {
		if !present[key] && !heldBy(item.Problem.Key, held) {
			gone = append(gone, key)
		}
	}
	sort.Strings(gone)
	for _, key := range gone {
		e := t.entries[key]
		delete(t.entries, key)
		if e.SentLevel > 0 {
			alerts = append(alerts, Alert{Kind: KindResolved, Problem: e.Problem, FirstSeen: e.FirstSeen, prev: e.SentLevel})
		}
	}
	return alerts
}

func heldBy(key string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

func (t *Tracker) CoreDown(now time.Time, cause string) []Alert {
	return t.observe(now, Problem{Key: CoreUnreachableKey, Category: "core", Level: 2, Text: "Ядро недоступно: " + cause, DelaySec: coreDownDelaySec})
}

func (t *Tracker) observe(now time.Time, p Problem) []Alert {
	key := t.key(p)
	e := t.entries[key]
	if e == nil {
		e = &entry{FirstSeen: now}
		t.entries[key] = e
	}
	e.Resolving = false
	e.Problem = p
	elapsed := now.Sub(e.FirstSeen)
	if !t.strict {
		elapsed += delaySlack
	}
	if elapsed < time.Duration(p.DelaySec)*time.Second || p.Level <= e.SentLevel {
		return nil
	}
	prev := e.SentLevel
	e.SentLevel = p.Level
	return []Alert{{Kind: KindProblem, Problem: p, FirstSeen: e.FirstSeen, prev: prev}}
}

func (t *Tracker) Failed(a Alert) {
	key := t.key(a.Problem)
	switch a.Kind {
	case KindProblem:
		if e := t.entries[key]; e != nil {
			e.SentLevel = a.prev
		}
	case KindResolved:
		if _, back := t.entries[key]; !back {
			t.entries[key] = &entry{SentLevel: a.prev, Problem: a.Problem, Resolving: true}
		}
	}
}

func (t *Tracker) MarshalJSON() ([]byte, error) {
	return json.Marshal(t.entries)
}

func (t *Tracker) UnmarshalJSON(data []byte) error {
	entries := map[string]*entry{}
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}
	if entries == nil {
		entries = map[string]*entry{}
	}
	for key, e := range entries {
		if e == nil {
			delete(entries, key)
		}
	}
	t.entries = entries
	return nil
}
