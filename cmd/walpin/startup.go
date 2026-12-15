package main

import (
	"fmt"
	"strings"
	"time"
)

// startup times the steps of starting a process, for one line in the log that
// says where a slow start spent its time.
type startup struct {
	began, last time.Time
	steps       []string
}

func newStartup() *startup {
	now := time.Now()
	return &startup{began: now, last: now}
}

// done names the step that has just ended.
func (s *startup) done(step string) {
	now := time.Now()
	s.steps = append(s.steps, fmt.Sprintf("%s %v", step, now.Sub(s.last).Round(time.Millisecond)))
	s.last = now
}

func (s *startup) String() string {
	return fmt.Sprintf("%v: %s", s.last.Sub(s.began).Round(time.Millisecond), strings.Join(s.steps, ", "))
}
