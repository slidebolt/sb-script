package engine

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	messenger "github.com/slidebolt/sb-messenger-sdk"
)

func listHolds(t *testing.T, msg messenger.Messenger) []messenger.Hold {
	t.Helper()
	resp, err := msg.Request(messenger.HoldListSubject, []byte("{}"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var list messenger.HoldList
	if err := json.Unmarshal(resp.Data, &list); err != nil {
		t.Fatal(err)
	}
	return list.Holds
}

func TestScriptHoldsTargetsWhileRunning(t *testing.T) {
	f := newEntityFixture(t)
	src := `Script("Party", {
		scopes = { "scope_a" },
		hold = { "color" },
		stop = function(ctx)
			ctx.targets:each(function(e) ctx.send(e, "light_set_color_temp", { mireds = 370 }) end)
		end,
	}, function(ctx)
		ctx.targets:each(function(e) ctx.send(e, "light_set_rgb", { r = 1, g = 2, b = 3 }) end)
	end)`
	if err := saveDefinition(t, f.store, "Party", src); err != nil {
		t.Fatal(err)
	}
	origins := make(chan string, 16)
	f.msg.Subscribe("plugin.dev1.light1.command.>", func(m *messenger.Message) {
		origins <- m.Headers[messenger.HeaderOriginScript]
	})
	f.start()

	a := "sb-script.script-party.scope_a"
	f.send(a, "switch_turn_on")
	f.waitRunning("Party", "scope_a", true)

	var holds []messenger.Hold
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if holds = listHolds(t, f.msg); len(holds) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(holds) != 1 || holds[0].Key != "plugin.dev1.light1" || !strings.HasPrefix(holds[0].Owner, "Party/scope_a#") ||
		len(holds[0].Aspects) != 1 || holds[0].Aspects[0] != "color" {
		t.Fatalf("holds = %+v", holds)
	}
	select {
	case origin := <-origins:
		if origin != holds[0].Owner {
			t.Fatalf("ctx.send origin %q, want hold owner %q", origin, holds[0].Owner)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("script command not seen")
	}

	f.send(a, "switch_turn_off")
	f.waitSent("plugin.dev1.light1.command.light_set_color_temp")
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(listHolds(t, f.msg)) == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("holds after stop = %+v", listHolds(t, f.msg))
}

func TestHardStopReleasesHoldBeforeReturning(t *testing.T) {
	f := newEntityFixture(t)
	src := `Script("Party", { scopes = { "scope_a" }, hold = true }, function(ctx) end)`
	if err := saveDefinition(t, f.store, "Party", src); err != nil {
		t.Fatal(err)
	}
	f.start()
	if _, err := f.eng.StartScript("Party", "scope_a"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(listHolds(t, f.msg)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("hold never taken")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := f.eng.StopScript("Party", "scope_a"); err != nil {
		t.Fatal(err)
	}
	if holds := listHolds(t, f.msg); len(holds) != 0 {
		t.Fatalf("hold still present right after a hard stop: %+v", holds)
	}
}
