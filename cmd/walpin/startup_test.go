package main

import (
	"regexp"
	"testing"
)

func TestStartupLine(t *testing.T) {
	s := newStartup()
	s.done("pin store")
	s.done("clusters")
	if got := s.String(); !regexp.MustCompile(`^\S+: pin store \S+, clusters \S+$`).MatchString(got) {
		t.Fatalf("got %q", got)
	}
}
