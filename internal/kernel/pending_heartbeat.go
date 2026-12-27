package kernel

import (
	"slices"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

type pendingHeartbeat struct {
	request HeartbeatRequest
	at      time.Time
	done    chan struct{}
}

// Keep worker reports in arrival order so they can bridge a writer stall
// longer than a lease TTL. Observer reports carry no worker leases and compete
// independently for the writer, where the hosted grant is checked.
func (s *service) queueHeartbeat(req HeartbeatRequest) (*pendingHeartbeat, <-chan struct{}) {
	s.heartbeatMu.Lock()
	defer s.heartbeatMu.Unlock()
	p := &pendingHeartbeat{request: req, at: utc(s.clock.Now())}
	if s.pendingHeartbeats == nil {
		s.pendingHeartbeats = make(map[domain.ID][]*pendingHeartbeat)
	}
	queue := s.pendingHeartbeats[req.NodeID]
	var previous <-chan struct{}
	if !heartbeatObserver(req) {
		p.done = make(chan struct{})
		for i := len(queue) - 1; i >= 0; i-- {
			if queue[i].done != nil {
				previous = queue[i].done
				break
			}
		}
	}
	s.pendingHeartbeats[req.NodeID] = append(queue, p)
	return p, previous
}

func (s *service) finishHeartbeat(p *pendingHeartbeat) {
	s.heartbeatMu.Lock()
	defer s.heartbeatMu.Unlock()
	id := p.request.NodeID
	queue := s.pendingHeartbeats[id]
	if len(queue) == 1 {
		delete(s.pendingHeartbeats, id)
	} else {
		i := slices.Index(queue, p)
		s.pendingHeartbeats[id] = slices.Delete(queue, i, i+1)
	}
	if p.done != nil {
		close(p.done)
	}
}

// pendingLeaseExpiry projects only renewals that would pass the ledger's
// timestamp and epoch checks. It never changes a stored lease.
func (s *service) pendingLeaseExpiry(run domain.Run) time.Time {
	if run.LeaseExpiresAt == nil {
		return time.Time{}
	}
	expires := *run.LeaseExpiresAt
	s.heartbeatMu.Lock()
	defer s.heartbeatMu.Unlock()
	for _, p := range s.pendingHeartbeats[run.NodeID] {
		if !p.at.Before(expires) {
			break
		}
		if slices.ContainsFunc(p.request.Leases, func(lease domain.LeaseHeartbeat) bool {
			return lease.RunID == run.ID && lease.LeaseEpoch == run.LeaseEpoch
		}) && p.at.Add(dispatch.LeaseTTL).After(expires) {
			expires = p.at.Add(dispatch.LeaseTTL)
		}
	}
	return expires
}

func (s *service) pendingNodeExpiry(hb domain.NodeHeartbeat) time.Time {
	expires := hb.LastSeenAt.Add(dispatch.LeaseTTL)
	s.heartbeatMu.Lock()
	defer s.heartbeatMu.Unlock()
	for _, p := range s.pendingHeartbeats[hb.NodeID] {
		if !p.at.Before(expires) {
			break
		}
		observer := heartbeatObserver(p.request)
		if observer && hb.Instance != "" || !observer && (supersededDrain(p.request, hb) || holdsForQualification(p.request, hb, p.at)) {
			continue
		}
		if next := p.at.Add(dispatch.LeaseTTL); next.After(expires) {
			expires = next
			hb.LastSeenAt = p.at
			if !observer {
				hb.Instance, hb.Draining = p.request.Instance, p.request.Draining
			}
		}
	}
	return expires
}
