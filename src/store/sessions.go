//go:build (amd64 || arm64) && (linux || darwin || windows)

package store

import (
	"context"
	"errors"
	"time"
)

// Only opaque, client-bound seals survive an invocation. The coordinator keeps
// requests that started with the same saved account from branching its tokens
// and provisioning state. Browser vault revisions also protect persisted state
// across server restarts and cache eviction.
type sessionEntry struct {
	gate      chan struct{}
	users     int
	used      time.Time
	sealed    string
	revision  uint64
	accountID string
}

const (
	maxCoordinatedSessions = 128
	maxCachedSessionBytes  = 32 << 20
)

func (s *Service) acquireSession(ctx context.Context, owner, id string) (*sessionEntry, error) {
	s.sessionsMu.Lock()
	if s.sessions == nil {
		s.sessions = make(map[string]*sessionEntry)
	}
	key := owner + "\x00" + id
	entry := s.sessions[key]
	if entry == nil {
		if len(s.sessions) >= maxCoordinatedSessions {
			s.evictSession(nil)
		}
		if len(s.sessions) >= maxCoordinatedSessions {
			s.sessionsMu.Unlock()
			return nil, errors.New("too many Apple account operations are active; retry shortly")
		}
		entry = &sessionEntry{gate: make(chan struct{}, 1)}
		entry.gate <- struct{}{}
		s.sessions[key] = entry
	}
	entry.users++
	entry.used = time.Now()
	s.sessionsMu.Unlock()
	select {
	case <-ctx.Done():
		s.sessionsMu.Lock()
		entry.users--
		s.sessionsMu.Unlock()
		return nil, ctx.Err()
	case <-entry.gate:
		return entry, nil
	}
}

// evictSession is called only with sessionsMu held. Waiting and active
// invocations retain their canonical state until the last user releases it.
func (s *Service) evictSession(keep *sessionEntry) bool {
	var oldest *sessionEntry
	var key string
	for candidate, entry := range s.sessions {
		if entry == keep || entry.users != 0 {
			continue
		}
		if oldest == nil || entry.used.Before(oldest.used) {
			oldest, key = entry, candidate
		}
	}
	if oldest == nil {
		return false
	}
	s.sessionBytes -= len(oldest.sealed)
	delete(s.sessions, key)
	return true
}

func (i *invocation) close() {
	if i.entry == nil {
		return
	}
	i.service.sessionsMu.Lock()
	i.entry.users--
	i.entry.used = time.Now()
	i.entry.gate <- struct{}{}
	for i.service.sessionBytes > maxCachedSessionBytes && i.service.evictSession(nil) {
	}
	i.service.sessionsMu.Unlock()
	i.entry = nil
}

func (i *invocation) cacheSession(sealed string) {
	if i.entry == nil {
		return
	}
	i.service.sessionsMu.Lock()
	account := sessionAccount(i.state)
	if i.entry.accountID != "" && account.DirectoryServicesID == "" {
		// A new sign-in challenge for the same email does not revoke or
		// replace another authenticated session's canonical credentials.
		i.service.sessionsMu.Unlock()
		return
	}
	i.service.sessionBytes += len(sealed) - len(i.entry.sealed)
	i.entry.sealed = sealed
	i.entry.revision = i.state.Revision
	i.entry.accountID = account.DirectoryServicesID
	i.service.sessionsMu.Unlock()
}

func (i *invocation) publicAccount() *Account {
	account, err := i.account()
	if err != nil {
		return nil
	}
	view := accountView(account)
	view.SessionID = i.state.SessionID
	view.Revision = i.state.Revision
	return &view
}

func (i *invocation) finish() (string, *Account, error) {
	sealed, err := i.seal()
	if err != nil {
		return "", nil, err
	}
	return sealed, i.publicAccount(), nil
}
