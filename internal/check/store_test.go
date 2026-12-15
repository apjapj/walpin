package check

import (
	"errors"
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
