package webview

import "sync"

// Serialized commands and explicit Close share one terminal transition.
// Even if closing the transport failed, that page can never be used again.
type pageState struct {
	mu      sync.Mutex
	next    int
	closed  bool
	onClose func()
}

func (p *pageState) unlock() {
	var release func()
	if p.closed {
		release, p.onClose = p.onClose, nil
	}
	p.mu.Unlock()
	if release != nil {
		release()
	}
}

type browserState struct {
	mu         sync.Mutex
	closed     bool
	pageErrors []error
	closeOnce  sync.Once
	closeErr   error
}

type attachedPages[P interface {
	Page
	comparable
}] map[P]struct{}

// Keep the failure for Browser.Close without retaining the page or its frames.
// After the browser takes the map, it owns every remaining close result.
func (pages *attachedPages[P]) remove(b *browserState, page P, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	delete(*pages, page)
	if err != nil {
		b.pageErrors = append(b.pageErrors, err)
	}
}

func (pages *attachedPages[P]) drain(b *browserState) []error {
	b.mu.Lock()
	b.closed = true
	pending, failures := *pages, b.pageErrors
	*pages, b.pageErrors = nil, nil
	b.mu.Unlock()

	for page := range pending {
		if err := page.Close(); err != nil {
			failures = append(failures, err)
		}
	}
	return failures
}
