//go:build !unix

package sqlite

type gate struct{}

func openGate(string) (*gate, error) { return &gate{}, nil }
func (g *gate) enter() error         { return nil }
func (g *gate) leave()               {}
func (g *gate) close() error         { return nil }
