package auth

import (
	"context"
	"sync"
	"time"
)

// failPause is how long a failed fetch is remembered, so that a provider that hangs costs one wait and not one per request.
const failPause = 15 * time.Second

// cached is a document of the provider's. One fetch runs at a time, outside the lock, and everyone who needs it waits for
// that one.
type cached[T any] struct {
	mu     sync.Mutex
	val    T // the last one that could be read
	at     time.Time
	err    error // of the last fetch
	failed time.Time
	wait   chan struct{} // closed when the fetch under way ends
}

// get returns the document when good says it will do, and fetches it otherwise. With an error it still returns the one from
// before, if there was one.
func (c *cached[T]) get(ctx context.Context, now func() time.Time, good func(T, time.Duration) bool, fetch func(context.Context) (T, error)) (T, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := now()
	if age := t.Sub(c.at); !c.at.IsZero() && age >= 0 && good(c.val, age) {
		return c.val, nil
	}
	if since := t.Sub(c.failed); c.err != nil && since >= 0 && since < failPause {
		return c.val, c.err
	}
	if c.wait == nil {
		done := make(chan struct{})
		c.wait = done
		go func() { // not bound to this request: others wait for it too, and the HTTP client has its own timeout
			v, err := fetch(context.WithoutCancel(ctx))
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.err = err; err == nil {
				c.val, c.at = v, now()
			} else {
				c.failed = now()
			}
			c.wait = nil
			close(done)
		}()
	}
	wait := c.wait
	c.mu.Unlock()
	var gone error
	select {
	case <-wait:
	case <-ctx.Done():
		gone = ctx.Err()
	}
	c.mu.Lock()
	if gone != nil {
		return c.val, gone
	}
	return c.val, c.err
}
