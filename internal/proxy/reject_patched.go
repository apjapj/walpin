//go:build pgproxy_reject

package proxy

import "github.com/DataDog/pg-proxy/pkg/session"

// rejectError makes a transaction that cannot start an error the client can
// retry on the same connection (SQLSTATE 40001), instead of ending its session.
// It needs the library with docs/patches/pg-proxy-retryable-begin.patch applied;
// see docs/proxy.md.
func rejectError(err error) error {
	return &session.RejectError{Code: "40001", Message: "walpin: the transaction could not be started, retry it: " + err.Error(), Cause: err}
}

// RejectsBegin says whether a failed Begin leaves the client's session open.
const RejectsBegin = true
