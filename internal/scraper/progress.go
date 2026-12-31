package scraper

import "sync"

// Progress is a place in a feed. Every post above it is saved, media included.
type Progress struct {
	Cursor string `json:"cursor,omitempty"`
	// Taken counts the posts kept so far, so that a resumed sync still respects MaxPosts.
	Taken int `json:"taken,omitempty"`
}

// feedPages reports how far a sync got. Downloads finish out of order, so a page counts only after all pages above it.
type feedPages struct {
	mu     sync.Mutex
	open   []*feedPage
	report func(Progress)
}

type feedPage struct {
	pending int
	failed  bool
	next    *Progress
}

func (p *feedPages) begin() *feedPage {
	p.mu.Lock()
	defer p.mu.Unlock()
	pg := &feedPage{}
	p.open = append(p.open, pg)
	return pg
}

func (p *feedPages) add(pg *feedPage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pg.pending++
}

func (p *feedPages) finish(pg *feedPage, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pg.pending--
	pg.failed = pg.failed || !ok
	p.flushLocked()
}

func (p *feedPages) fail(pg *feedPage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pg.failed = true
}

// end closes a page whose posts are all queued; next is where the page after it starts.
func (p *feedPages) end(pg *feedPage, next Progress) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pg.next = &next
	p.flushLocked()
}

func (p *feedPages) flushLocked() {
	var reached *Progress
	for len(p.open) > 0 {
		pg := p.open[0]
		if pg.next == nil || pg.pending > 0 || pg.failed {
			break
		}
		reached = pg.next
		p.open = p.open[1:]
	}
	if reached != nil && p.report != nil {
		p.report(*reached)
	}
}
