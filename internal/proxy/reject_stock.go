//go:build !pgproxy_reject

package proxy

// rejectError is how a transaction that cannot start is reported. With the
// library as pinned, any error ends the client's session.
func rejectError(err error) error { return err }

// RejectsBegin says whether a failed Begin leaves the client's session open.
const RejectsBegin = false
