package engine

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	lua "github.com/yuin/gopher-lua"

	messenger "github.com/slidebolt/sb-messenger-sdk"
)

// A Script can hold aspects of its targets while it runs:
//
//	Script("PartyLights",  {scopes = {...}, hold = {"color"}}, fn)
//	Script("LightShow",    {scopes = {...}, hold = true}, fn)   -- everything
//
// sb-storage-server keeps the hold: changes confined to held aspects are
// stored but not published, and commands from anyone else that touch a held
// aspect are refused (sb-messenger-sdk). The hold is renewed while the
// instance's VM runs, including while a graceful stop runs its stop option,
// and released when the VM closes. If sb-script dies, the hold expires.

var (
	holdRenewEvery = 10 * time.Second
	holdTTLSeconds = 30
)

// parseHoldOption reads the Script hold option: true, or a list of aspects.
func parseHoldOption(v lua.LValue) []string {
	switch val := v.(type) {
	case lua.LBool:
		if bool(val) {
			return []string{messenger.HoldAll}
		}
	case *lua.LTable:
		var out []string
		val.ForEach(func(_, item lua.LValue) {
			if s, ok := item.(lua.LString); ok && s != "" {
				out = append(out, string(s))
			}
		})
		return dedupeStrings(out)
	}
	return nil
}

func newHoldOwner(name, queryRef string, now time.Time) string {
	return fmt.Sprintf("%s/%s#%d", name, queryRef, now.UnixNano())
}

// holder keeps one instance's hold. Requests are serialized so a renewal can
// never land after the release.
type holder struct {
	e        *Engine
	rt       *activationRuntime
	mu       sync.Mutex
	held     map[string]bool
	released bool
}

// startHold holds the instance's targets until its VM closes. Hard stops
// release it synchronously (releaseHold) so a command sent right after the
// stop is not refused.
func (e *Engine) startHold(rt *activationRuntime, vm *luaVM) {
	if len(rt.holdAspects) == 0 {
		return
	}
	h := &holder{e: e, rt: rt, held: map[string]bool{}}
	e.mu.Lock()
	if e.holders == nil {
		e.holders = map[*luaVM]*holder{}
	}
	e.holders[vm] = h
	e.mu.Unlock()
	go func() {
		h.renew()
		rt.log("script.hold.started", "info", "script holds its targets", "", map[string]any{
			"owner": rt.holdOwner, "aspects": rt.holdAspects, "targets": len(h.held),
		})
		tick := time.NewTicker(holdRenewEvery)
		defer tick.Stop()
		for {
			select {
			case <-vm.done:
				e.releaseHold(vm)
				return
			case <-tick.C:
				h.renew()
			}
		}
	}()
}

func (h *holder) renew() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return
	}
	keys := []string{}
	current := map[string]bool{}
	for _, target := range h.rt.resolveTargets(h.rt.spec.targets) {
		key := target.Key()
		if !current[key] {
			current[key] = true
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	var dropped []string
	for key := range h.held {
		if !current[key] {
			dropped = append(dropped, key)
		}
	}
	if len(dropped) > 0 {
		h.e.holdRequest("storage.unhold", h.rt.holdOwner, dropped, nil)
	}
	if len(keys) > 0 {
		h.e.holdRequest("storage.hold", h.rt.holdOwner, keys, h.rt.holdAspects)
	}
	h.held = current
}

// releaseHold releases the hold of vm's instance, if it has one, and waits
// for storage to confirm.
func (e *Engine) releaseHold(vm *luaVM) {
	e.mu.Lock()
	h := e.holders[vm]
	delete(e.holders, vm)
	e.mu.Unlock()
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return
	}
	h.released = true
	e.holdRequest("storage.unhold", h.rt.holdOwner, nil, nil)
	h.rt.log("script.hold.released", "info", "script released its targets", "", map[string]any{"owner": h.rt.holdOwner})
}

func (e *Engine) holdRequest(subject, owner string, keys, aspects []string) {
	body, _ := json.Marshal(map[string]any{
		"owner": owner, "keys": keys, "aspects": aspects, "ttlSeconds": holdTTLSeconds,
	})
	resp, err := e.msg.Request(subject, body, 3*time.Second)
	if err != nil {
		slog.Warn("sb-script: hold request failed", "subject", subject, "owner", owner, "err", err)
		return
	}
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if json.Unmarshal(resp.Data, &out) == nil && out.Error != "" {
		slog.Warn("sb-script: hold request refused", "subject", subject, "owner", owner, "err", out.Error)
	}
}
