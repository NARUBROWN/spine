package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"sync"
	"time"

	eventadapter "github.com/NARUBROWN/spine/contract/event"
	public "github.com/NARUBROWN/spine/pkg/event/publish"
)

// Binding identifies the platform responsible for each transmission result.
// Destinations restricts which logical event destinations route to this platform.
// An empty Destinations slice accepts any destination as a wildcard.
type Binding struct {
	Name         string
	Publisher    EventPublisher
	Destinations []string
}

type publisherBinding struct {
	name         string
	publisher    EventPublisher
	destinations map[string]struct{}
}

func (b publisherBinding) accepts(destination string) bool {
	if len(b.destinations) == 0 {
		return true
	}
	_, ok := b.destinations[destination]
	return ok
}

type Publisher struct {
	bindings       []publisherBinding
	bindingsByName map[string]int
	mu             sync.Mutex
	closing        bool
	active         sync.WaitGroup
	closeOnce      sync.Once
	closeDone      chan struct{}
}

func NewPublisher(bindings ...Binding) (*Publisher, error) {
	resolved := make([]publisherBinding, len(bindings))
	byName := make(map[string]int, len(bindings))
	for i, binding := range bindings {
		if isNilEventPublisher(binding.Publisher) {
			return nil, fmt.Errorf("event publisher[%d] cannot be nil", i)
		}
		if strings.TrimSpace(binding.Name) != "" {
			if _, exists := byName[binding.Name]; exists {
				return nil, fmt.Errorf("duplicate event publisher name %q", binding.Name)
			}
			byName[binding.Name] = i
		}
		var destinations map[string]struct{}
		if len(binding.Destinations) > 0 {
			destinations = make(map[string]struct{}, len(binding.Destinations))
			for j, destination := range binding.Destinations {
				if strings.TrimSpace(destination) == "" {
					return nil, fmt.Errorf("event publisher[%d] destination[%d] cannot be empty", i, j)
				}
				destinations[destination] = struct{}{}
			}
		}
		resolved[i] = publisherBinding{
			name:         binding.Name,
			publisher:    binding.Publisher,
			destinations: destinations,
		}
	}
	return &Publisher{
		bindings:       resolved,
		bindingsByName: byName,
		closeDone:      make(chan struct{}),
	}, nil
}

func isNilEventPublisher(publisher EventPublisher) bool {
	if publisher == nil {
		return true
	}
	v := reflect.ValueOf(publisher)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

func (p *Publisher) selectBindings(destination string, adapters []string) ([]publisherBinding, error) {
	if len(adapters) > 0 {
		targets := make([]publisherBinding, 0, len(adapters))
		seen := make(map[string]struct{}, len(adapters))
		for _, name := range adapters {
			if strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("%w: %q", public.ErrUnknownAdapter, name)
			}
			index, exists := p.bindingsByName[name]
			if !exists {
				return nil, fmt.Errorf("%w: %q", public.ErrUnknownAdapter, name)
			}
			if _, duplicate := seen[name]; duplicate {
				continue
			}
			seen[name] = struct{}{}
			targets = append(targets, p.bindings[index])
		}
		for _, binding := range targets {
			if !binding.accepts(destination) {
				return nil, fmt.Errorf("%w: %s (%s)", public.ErrDestinationUnrouted, destination, binding.name)
			}
		}
		return targets, nil
	}

	allMatch := true
	for _, binding := range p.bindings {
		if !binding.accepts(destination) {
			allMatch = false
			break
		}
	}
	if allMatch {
		return p.bindings, nil
	}

	targets := make([]publisherBinding, 0, len(p.bindings))
	for _, binding := range p.bindings {
		if binding.accepts(destination) {
			targets = append(targets, binding)
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("%w: %s", public.ErrDestinationUnrouted, destination)
	}
	return targets, nil
}

// Event resolves matching platforms, serializes once, and waits for all selected platforms, including on partial failure.
// Failures are joined in target order and retain their original identity.
func (p *Publisher) Event(ctx context.Context, destination string, fields public.Fields, options ...public.Option) error {
	if ctx == nil {
		return errors.New("event context is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(destination) == "" {
		return errors.New("event destination is empty")
	}
	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return eventadapter.ErrInvalidState
	}
	p.active.Add(1)
	p.mu.Unlock()
	defer p.active.Done()
	if len(p.bindings) == 0 {
		return public.ErrUnavailable
	}
	settings := public.Options{}
	for _, option := range options {
		if option != nil {
			option(&settings)
		}
	}
	targets, err := p.selectBindings(destination, settings.Adapters)
	if err != nil {
		return err
	}
	metadata := maps.Clone(settings.Metadata)
	if settings.MessageID != "" {
		if metadata == nil {
			metadata = make(map[string]string)
		}
		metadata["message_id"] = settings.MessageID
	}
	at := settings.OccurredAt
	if at.IsZero() {
		at = time.Now()
	}
	if fields == nil {
		fields = public.Fields{}
	}
	payload, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("serialize event (%s): %w", destination, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	message := eventadapter.Message{EventName: destination, OccurredAt: at, Payload: payload, Metadata: metadata}
	results := make([]error, len(targets))
	var wg sync.WaitGroup
	for index, binding := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					if cause, ok := recovered.(error); ok {
						results[index] = fmt.Errorf("%s publisher panicked (%s): %w", binding.name, destination, cause)
					} else {
						results[index] = fmt.Errorf("%s publisher panicked (%s): %v", binding.name, destination, recovered)
					}
				}
			}()
			if err := binding.publisher.Publish(ctx, message); err != nil {
				results[index] = fmt.Errorf("%s publish (%s): %w", binding.name, destination, err)
			}
		}()
	}
	wg.Wait()
	return errors.Join(results...)
}

// Close rejects new calls and waits for admitted calls. It does not cancel callers.
// A wait timeout leaves cleanup running; a later Close can wait for the same result.
func (p *Publisher) Close(ctx context.Context) error {
	if ctx == nil {
		return errors.New("event close context is nil")
	}
	p.closeOnce.Do(func() {
		p.StopAccepting()
		go func() { p.active.Wait(); close(p.closeDone) }()
	})
	select {
	case <-p.closeDone:
		return nil
	default:
	}
	select {
	case <-p.closeDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// StopAccepting closes admission before platform shutdown cancels pending creation.
func (p *Publisher) StopAccepting() {
	p.mu.Lock()
	p.closing = true
	p.mu.Unlock()
}
