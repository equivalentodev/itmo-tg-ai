// Package trace collects structured operation timings without user messages or prompts.
package trace

import (
	"context"
	"crypto/rand"
	"fmt"
	"sync"
	"time"
)

type Span struct {
	ID, Parent, Component, Operation string
	Started, Finished                time.Time
	Status, Tool, Model, Code        string
	Route                            string
	Confidence                       *float64
	InputTokens, OutputTokens        int
}

type Trace struct {
	ID, RequestID string
	ActorID       int64
	Started       time.Time
	Spans         []Span
}

type Store interface {
	SaveTrace(context.Context, Trace) error
	GetTrace(context.Context, int64, string) (Trace, bool, error)
}

type collector struct {
	mu    sync.Mutex
	trace Trace
}

type key uint8

const (
	collectorKey key = iota
	parentKey
)

func NewID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func Start(ctx context.Context, actor int64, request string) context.Context {
	if request == "" {
		request = NewID()
	}
	c := &collector{trace: Trace{ID: NewID(), RequestID: request, ActorID: actor, Started: time.Now()}}
	return context.WithValue(ctx, collectorKey, c)
}

func Info(ctx context.Context) (traceID, requestID string) {
	if c, ok := ctx.Value(collectorKey).(*collector); ok {
		return c.trace.ID, c.trace.RequestID
	}
	return "", ""
}

// Begin returns a child context and a completion function. Callers supply only structured diagnostics.
func Begin(ctx context.Context, component, operation string) (context.Context, func(Span)) {
	c, ok := ctx.Value(collectorKey).(*collector)
	if !ok {
		return ctx, func(Span) {}
	}
	id, started := NewID(), time.Now()
	parent, _ := ctx.Value(parentKey).(string)
	return context.WithValue(ctx, parentKey, id), func(s Span) {
		s.ID, s.Parent, s.Started, s.Finished = id, parent, started, time.Now()
		s.Component, s.Operation = component, operation
		if s.Status == "" {
			s.Status = "ok"
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.trace.Spans = append(c.trace.Spans, s)
	}
}

func Snapshot(ctx context.Context) Trace {
	c, ok := ctx.Value(collectorKey).(*collector)
	if !ok {
		return Trace{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.trace
	t.Spans = append([]Span(nil), t.Spans...)
	return t
}
