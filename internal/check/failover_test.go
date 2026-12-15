package check

import (
	"strings"
	"testing"

	"github.com/apjapj/walpin/internal/pin"
)

func first(rs []Result) Result {
	if len(rs) == 0 {
		return Result{Level: -1}
	}
	return rs[0]
}

func TestJudgeFailover(t *testing.T) {
	tests := []struct {
		name  string
		info  failoverInfo
		level Level
		frag  string
	}{
		{"16 with a standby", failoverInfo{Version: 160004, Standbys: 1}, Warn, "17 needed"},
		{"17, slot not a failover slot", failoverInfo{Version: 170002, Standbys: 1, SlotFound: true}, Warn, "not a failover slot"},
		{"18, failover slot, nothing held back", failoverInfo{Version: 180000, Standbys: 1, SlotFound: true, SlotFailover: true, SyncName: "synchronized_standby_slots"}, Warn, "synchronized_standby_slots is empty"},
		{"names the setting it found", failoverInfo{Version: 170000, Standbys: 1, SlotFound: true, SlotFailover: true, SyncName: "standby_slot_names"}, Warn, "standby_slot_names is empty"},
		{"all in place", failoverInfo{Version: 190000, Standbys: 2, SlotFound: true, SlotFailover: true, SyncName: "synchronized_standby_slots", SyncValue: "standby1"}, OK, "held back for standby1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := first(judgeFailover(pin.Blue, "from_blue", tt.info))
			if r.Level != tt.level || !strings.Contains(r.Message, tt.frag) {
				t.Fatalf("got %v %q, want %v containing %q", r.Level, r.Message, tt.level, tt.frag)
			}
		})
	}
	// A missing slot is Cluster's finding, not this one's.
	if rs := judgeFailover(pin.Blue, "x", failoverInfo{Version: 180000, Standbys: 1}); len(rs) != 0 {
		t.Fatalf("missing slot gave %v", rs)
	}
}

func TestJudgeStandby(t *testing.T) {
	good := standbyInfo{Version: 180000, InRecovery: true, SyncSlots: "on", Feedback: "on",
		PrimarySlot: "standby1", WalLevel: "logical", ConnInfo: "host=blue user=repl dbname=postgres", SlotFound: true, Synced: true}
	if r := first(judgeStandby(pin.Blue, "from_blue", good)); r.Level != OK {
		t.Fatalf("good standby: %v %q", r.Level, r.Message)
	}
	tests := []struct {
		name string
		mod  func(*standbyInfo)
		frag string
	}{
		{"not a standby", func(i *standbyInfo) { i.InRecovery = false }, "not a standby"},
		{"16", func(i *standbyInfo) { i.Version = 160000 }, "needs 17"},
		{"sync off", func(i *standbyInfo) { i.SyncSlots = "off" }, "sync_replication_slots"},
		{"no feedback", func(i *standbyInfo) { i.Feedback = "off" }, "hot_standby_feedback"},
		{"wal_level replica", func(i *standbyInfo) { i.WalLevel = "replica" }, "wal_level"},
		{"no physical slot", func(i *standbyInfo) { i.PrimarySlot = "" }, "primary_slot_name"},
		{"no dbname", func(i *standbyInfo) { i.ConnInfo = "host=blue user=repl" }, "dbname"},
		{"slot absent", func(i *standbyInfo) { i.SlotFound, i.Synced = false, false }, "not on the standby yet"},
		{"slot not synced", func(i *standbyInfo) { i.Synced = false }, "not synchronised"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i := good
			tt.mod(&i)
			rs := judgeStandby(pin.Green, "from_green", i)
			if r := first(rs); r.Level != Warn || !strings.Contains(r.Message, tt.frag) {
				t.Fatalf("got %v %q, want a warning containing %q", r.Level, r.Message, tt.frag)
			}
		})
	}
}
