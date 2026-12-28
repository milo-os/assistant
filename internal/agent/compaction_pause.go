package agent

import (
	"maps"
	"sync"
	"time"
)

const compactionRetryDelay = 5 * time.Minute

type compactionPauses struct {
	mu    sync.Mutex
	until map[[2]string]time.Time
}

func (p *compactionPauses) active(params Params) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Now().Before(p.until[[2]string{params.ProjectName, params.ContextID}])
}

func (p *compactionPauses) start(params Params) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(p.until, func(_ [2]string, until time.Time) bool { return !now.Before(until) })
	if p.until == nil {
		p.until = map[[2]string]time.Time{}
	}
	p.until[[2]string{params.ProjectName, params.ContextID}] = now.Add(compactionRetryDelay)
}
