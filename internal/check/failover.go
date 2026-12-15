package check

import (
	"context"
	"fmt"
	"strings"

	"github.com/apjapj/walpin/internal/pin"
)

// Failover slots (PostgreSQL 17): a logical slot made with failover = true is
// copied to a physical standby, so that after a promotion the other cluster's
// subscription can carry on from where it was. Without it the subscription is
// lost with the old primary and must be rebuilt, which for walpin means pins on
// the promoted cluster can no longer be released until it is.
//
// The checks here read only. FailoverSlot looks at the cluster with the slot;
// StandbyReady looks at one of its standbys.

const failoverDocs = "https://www.postgresql.org/docs/17/logical-replication-failover.html"

// failoverInfo is what FailoverSlot reads from a cluster.
type failoverInfo struct {
	Version      int    // server_version_num
	Standbys     int    // physical standbys streaming from it
	SlotFound    bool   // the named slot exists
	SlotFailover bool   // and has failover = true (17 and later)
	SyncName     string // synchronized_standby_slots (standby_slot_names in some pre-release builds)
	SyncValue    string
}

// FailoverSlot reports whether the slot the other cluster subscribes through
// would survive a promotion of one of this cluster's standbys. A cluster with
// no standby has nothing to report.
func FailoverSlot(ctx context.Context, cl pin.Cluster, q Querier, slot string) []Result {
	var info failoverInfo
	rows, err := q.Query(ctx, `
		SELECT current_setting('server_version_num')::int,
		       (SELECT count(*) FROM pg_stat_replication r
		         WHERE NOT EXISTS (SELECT 1 FROM pg_replication_slots s
		                            WHERE s.active_pid = r.pid AND s.slot_type = 'logical'))::int`)
	if err == nil {
		if rows.Next() {
			err = rows.Scan(&info.Version, &info.Standbys)
		}
		rows.Close() // the connection takes no other query while rows are open
		if err == nil {
			err = rows.Err()
		}
	}
	if err != nil {
		return []Result{{cl, Warn, fmt.Sprintf("standbys and failover slots: %v", err)}}
	}
	if info.Standbys == 0 {
		return nil
	}
	if info.Version >= 170000 {
		// The failover column exists from 17. The setting is synchronized_standby_slots in 17 and later;
		// a development build of 17 called it standby_slot_names, so read whichever exists.
		c := &collector{cl: cl}
		found, err := rowsOf[struct{ Failover bool }](ctx, q, "SELECT failover FROM pg_replication_slots WHERE slot_name = $1", slot)
		if err != nil {
			return []Result{{cl, Warn, fmt.Sprintf("failover flag of slot %q: %v", slot, err)}}
		}
		info.SlotFound = len(found) > 0
		info.SlotFailover = info.SlotFound && found[0].Failover
		names, err := rowsOf[struct{ Name, Setting string }](ctx, q,
			"SELECT name, setting FROM pg_settings WHERE name IN ('synchronized_standby_slots', 'standby_slot_names')")
		if err != nil {
			c.add(Warn, "synchronized standby slots: %v", err)
		} else if len(names) > 0 {
			info.SyncName, info.SyncValue = names[0].Name, names[0].Setting
		}
		return append(c.out, judgeFailover(cl, slot, info)...)
	}
	return judgeFailover(cl, slot, info)
}

func judgeFailover(cl pin.Cluster, slot string, i failoverInfo) []Result {
	c := &collector{cl: cl}
	switch {
	case i.Version < 170000:
		c.add(Warn, "a standby is attached, but PostgreSQL %d cannot keep logical slots over a promotion (17 needed): after one, slot %q is gone and the other cluster's subscription must be rebuilt (%s)", i.Version/10000, slot, failoverDocs)
	case !i.SlotFound:
		// The slot line of Cluster already fails for a missing slot.
	case !i.SlotFailover:
		c.add(Warn, "slot %q is not a failover slot, and %d standby(s) are attached: after a promotion the other cluster's subscription would have no slot to continue from. Set failover = true on that subscription (ALTER SUBSCRIPTION ... SET (failover = true); see %s)", slot, i.Standbys, failoverDocs)
	case strings.TrimSpace(i.SyncValue) == "":
		c.add(Warn, "slot %q is a failover slot, but %s is empty: the subscriber can get ahead of the standby's copy of the slot, so after a promotion it may have to be rebuilt. List the standby's physical slot there", slot, orName(i.SyncName))
	default:
		c.add(OK, "slot %q is a failover slot, held back for %s", slot, i.SyncValue)
	}
	return c.out
}

func orName(name string) string {
	if name == "" {
		return "synchronized_standby_slots"
	}
	return name
}

// standbyInfo is what StandbyReady reads from a standby.
type standbyInfo struct {
	Version     int
	InRecovery  bool
	SyncSlots   string
	Feedback    string
	PrimarySlot string
	ConnInfo    string
	WalLevel    string
	SlotFound   bool
	Synced      bool
}

// StandbyReady reports whether a standby of this cluster would take over the
// slot: slot synchronisation on, feedback on, a physical slot to the primary
// and a database in primary_conninfo, and the slot already copied.
func StandbyReady(ctx context.Context, cl pin.Cluster, q Querier, slot string) []Result {
	var i standbyInfo
	rows, err := q.Query(ctx, `
		SELECT current_setting('server_version_num')::int, pg_is_in_recovery(),
		       coalesce(current_setting('sync_replication_slots', true), ''),
		       current_setting('hot_standby_feedback'),
		       coalesce(current_setting('primary_slot_name', true), ''),
		       coalesce(current_setting('primary_conninfo', true), ''),
		       current_setting('wal_level')`)
	if err == nil {
		if rows.Next() {
			err = rows.Scan(&i.Version, &i.InRecovery, &i.SyncSlots, &i.Feedback, &i.PrimarySlot, &i.ConnInfo, &i.WalLevel)
		}
		rows.Close()
		if err == nil {
			err = rows.Err()
		}
	}
	if err != nil {
		return []Result{{cl, Warn, fmt.Sprintf("standby settings: %v", err)}}
	}
	if i.Version >= 170000 && i.InRecovery {
		found, err := rowsOf[struct{ Synced bool }](ctx, q, "SELECT synced FROM pg_replication_slots WHERE slot_name = $1", slot)
		if err != nil {
			return []Result{{cl, Warn, fmt.Sprintf("slot %q on the standby: %v", slot, err)}}
		}
		i.SlotFound = len(found) > 0
		i.Synced = i.SlotFound && found[0].Synced
	}
	return judgeStandby(cl, slot, i)
}

func judgeStandby(cl pin.Cluster, slot string, i standbyInfo) []Result {
	c := &collector{cl: cl}
	if !i.InRecovery {
		c.add(Warn, "the standby connection is not a standby (pg_is_in_recovery is false): give the standby's own address")
		return c.out
	}
	if i.Version < 170000 {
		c.add(Warn, "the standby runs PostgreSQL %d: slot synchronisation needs 17", i.Version/10000)
		return c.out
	}
	bad := 0
	if i.SyncSlots != "on" {
		bad++
		c.add(Warn, "standby: sync_replication_slots is %q, must be on, or the slot is not copied to it", i.SyncSlots)
	}
	if i.Feedback != "on" {
		bad++
		c.add(Warn, "standby: hot_standby_feedback is %q, must be on, or the copied slot can lose the rows it needs", i.Feedback)
	}
	if i.WalLevel != "logical" {
		bad++
		c.add(Warn, "standby: wal_level is %q, must be logical, or slot synchronisation does not run (it logs \"requires wal_level >= logical\")", i.WalLevel)
	}
	if i.PrimarySlot == "" {
		bad++
		c.add(Warn, "standby: primary_slot_name is empty: slot synchronisation needs a physical slot to the primary")
	}
	if !strings.Contains(i.ConnInfo, "dbname=") {
		bad++
		c.add(Warn, "standby: primary_conninfo has no dbname: slot synchronisation needs one (dbname=postgres will do)")
	}
	switch {
	case !i.SlotFound:
		bad++
		c.add(Warn, "slot %q is not on the standby yet: it is copied only once sync_replication_slots works and the slot is a failover slot", slot)
	case !i.Synced:
		bad++
		c.add(Warn, "slot %q is on the standby but not synchronised from the primary yet", slot)
	}
	if bad == 0 {
		c.add(OK, "standby is ready to take over slot %q", slot)
	}
	return c.out
}
