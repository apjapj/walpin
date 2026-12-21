package check

import (
	"time"

	"errors"
	"github.com/apjapj/walpin/internal/pin/postgres"
	"strings"
	"testing"

	"github.com/apjapj/walpin/internal/pin"
)

func hasMsg(rs []Result, l Level, frag string) bool {
	for _, r := range rs {
		if r.Level == l && strings.Contains(r.Message, frag) {
			return true
		}
	}
	return false
}

func TestJudgeStore(t *testing.T) {
	e := pin.Epoch{System: "7001", Timeline: 3}
	cur := pin.StoreRecord{Recorded: true, System: "7001", Claimed: 3, Settled: 3}
	good := StoreInfo{Epoch: e, SyncNames: "*", Standbys: []Standby{{"standby", "streaming", "sync"}},
		Records: map[pin.Cluster]pin.StoreRecord{pin.Blue: cur, pin.Green: cur}}

	rs := JudgeStore(good)
	if Worst(rs) != OK {
		t.Fatalf("a healthy store: %v", rs)
	}

	tests := []struct {
		name  string
		mod   func(*StoreInfo)
		level Level
		frag  string
	}{
		{"store address is a standby", func(i *StoreInfo) { i.InRecovery = true }, Fail, "reaches a standby"},
		{"no standby", func(i *StoreInfo) { i.Standbys = nil }, Warn, "no standby"},
		{"asynchronous", func(i *StoreInfo) { i.SyncNames = "" }, Warn, "asynchronous"},
		{"names set but none synchronous", func(i *StoreInfo) { i.Standbys = []Standby{{"standby", "streaming", "async"}} }, Fail, "every commit"},
		{"standby catching up", func(i *StoreInfo) { i.Standbys = []Standby{{"standby", "catchup", "sync"}} }, Warn, "not streaming"},
		{"a cluster refuses it", func(i *StoreInfo) {
			i.Records = map[pin.Cluster]pin.StoreRecord{pin.Blue: cur, pin.Green: {Recorded: true, System: "9999", Claimed: 3, Settled: 3}}
		}, Fail, "green refuses"},
		{"a cluster is behind on the timeline", func(i *StoreInfo) {
			i.Records = map[pin.Cluster]pin.StoreRecord{pin.Blue: {Recorded: true, System: "7001", Claimed: 2, Settled: 2}}
		}, Warn, "blue: store"},
		{"nothing recorded yet", func(i *StoreInfo) { i.Records = map[pin.Cluster]pin.StoreRecord{pin.Blue: {}, pin.Green: {}} }, OK, "not recorded a store yet"},
		{"small min_wal_size", func(i *StoreInfo) { i.MinWALSize = 80 << 20 }, OK, "min_wal_size is 80 MB"},
		{"no snapshot held", func(i *StoreInfo) {}, OK, "no snapshot is held open"},
		{"a short snapshot", func(i *StoreInfo) {
			i.Health = postgres.Health{OldestSnapshot: 5 * time.Second, HeldBy: "psql, user app, active, pid 7"}
		}, OK, "5s old (a session (psql, user app, active, pid 7))"},
		{"a snapshot held for long", func(i *StoreInfo) {
			i.Health = postgres.Health{OldestSnapshot: 90 * time.Minute, HeldBy: "pg_dump, user backup, idle in transaction, pid 7", PinsDead: 400000, PinsLive: 64}
		}, Warn, "a session (pg_dump, user backup, idle in transaction, pid 7) on the pin store server has held a snapshot for 1h30m0s"},
		{"a forgotten prepared transaction", func(i *StoreInfo) { i.Health = postgres.Health{OldestPrepared: time.Hour} }, Warn, "a prepared transaction on the pin store server"},
		{"health unreadable", func(i *StoreInfo) { i.HealthErr = errors.New("permission denied") }, Warn, "cannot see whether a snapshot is held"},
		{"a record cannot be read", func(i *StoreInfo) {
			i.Records = nil
			i.RecordErrs = map[pin.Cluster]error{pin.Green: errors.New("boom")}
		}, Warn, "cannot be read"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i := good
			tt.mod(&i)
			if rs := JudgeStore(i); !hasMsg(rs, tt.level, tt.frag) {
				t.Fatalf("want %v containing %q, got %v", tt.level, tt.frag, rs)
			}
		})
	}
}
