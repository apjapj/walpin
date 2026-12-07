// Package router chooses the cluster for each transaction.
package router

import (
	"hash/fnv"

	"github.com/apjapj/walpin/internal/pin"
)

// Preferred returns the cluster the migration ramp assigns to a tenant that has
// no pin. percent is the share of tenants on green; a tenant that has moved to
// green stays there as percent rises.
func Preferred(migrationID, tenant string, percent int) pin.Cluster {
	h := fnv.New32a()
	h.Write([]byte(migrationID + "::" + tenant))
	if int(h.Sum32()%100) < percent {
		return pin.Green
	}
	return pin.Blue
}
