// Package publish defines the application-owned synchronous event publisher.
package publish

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"
)

// ErrUnavailable means the application has no publishing platform.
var ErrUnavailable = errors.New("event publisher is unavailable")

// ErrDestinationUnrouted means no matching publishing platform accepts the destination.
var ErrDestinationUnrouted = errors.New("event destination has no matching publisher")

// ErrUnknownAdapter means WithAdapters referenced an empty or unregistered publishing adapter.
var ErrUnknownAdapter = errors.New("event publisher adapter is unknown")

// Fields is the JSON object sent as an event body. Do not mutate it during Event.
type Fields map[string]any

// Publisher is injected by Spine after preparing WithEventAdapter factories.
// Event routes to matching publishing platforms (or those named by WithAdapters) and waits for their transmission results.
// A successful send is not rolled back by later handler or response errors.
// Errors and cancellation can follow broker acceptance; retries can duplicate delivery.
type Publisher interface {
	Event(context.Context, string, Fields, ...Option) error
}

// Options carries per-call metadata and adapter routing overrides. Applications normally use the With functions.
// MessageID is carried in Metadata["message_id"]; no identifier is generated.
// Adapters restricts publishing to the named platforms when non-empty.
type Options struct {
	MessageID  string
	OccurredAt time.Time
	Metadata   map[string]string
	Adapters   []string
}

// Option configures one immediate Event call. Later options override earlier values.
type Option func(*Options)

// WithMessageID preserves an outbox identifier across explicit retries.
func WithMessageID(id string) Option { return func(o *Options) { o.MessageID = id } }

// WithOccurredAt preserves the original event time across explicit retries.
func WithOccurredAt(at time.Time) Option { return func(o *Options) { o.OccurredAt = at } }

// WithMetadata snapshots metadata so the option can be reused by concurrent calls.
func WithMetadata(metadata map[string]string) Option {
	snapshot := maps.Clone(metadata)
	return func(o *Options) { o.Metadata = maps.Clone(snapshot) }
}

// WithAdapters restricts one Event call to the named publishing platforms.
// The slice is snapshotted so the option can be reused safely by concurrent calls.
func WithAdapters(names ...string) Option {
	snapshot := slices.Clone(names)
	return func(o *Options) { o.Adapters = slices.Clone(snapshot) }
}
