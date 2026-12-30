package musicbrainz

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/idna"
)

// ServerCooldownStore shares self-hosted Retry-After deadlines across processes.
// Extend must atomically retain the later deadline.
type ServerCooldownStore interface {
	MusicBrainzServerCooldown(context.Context, [32]byte) (time.Time, error)
	ExtendMusicBrainzServerCooldown(context.Context, [32]byte, time.Time) error
}

type serverCooldowns struct {
	store ServerCooldownStore
	mu    sync.Mutex
	local map[[32]byte]time.Time
}

// ServerCooldownError denotes a rejected, rolled-back dispatch reservation.
type ServerCooldownError struct{ Until time.Time }

func (*ServerCooldownError) Error() string { return "MusicBrainz server cooldown active" }

// CheckServerCooldown is the executor's final admission check under the
// transaction fence. A concurrent response can precede its durable write.
func (r DeliveryRequest) CheckServerCooldown(saved time.Time) error {
	if r.servers != nil {
		r.servers.mu.Lock()
		local := r.servers.local[r.ServerSHA256]
		r.servers.mu.Unlock()
		if local.After(saved) {
			saved = local
		}
	}
	if saved.After(time.Now()) {
		return &ServerCooldownError{Until: saved}
	}
	return nil
}

var errCooldownWrite = errors.New("MusicBrainz server cooldown could not be persisted")

func serverHost(host string) string {
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	if ascii, err := idna.Lookup.ToASCII(host); err == nil {
		host = ascii
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// A website prefix, credentials and a configuration rotation do not change
// the origin. Include the scheme even when both services use the same port.
func serverDigest(u *url.URL) [32]byte {
	scheme := strings.ToLower(u.Scheme)
	host := serverHost(u.Hostname())
	port := u.Port()
	switch {
	case port != "":
		if value, err := strconv.ParseUint(port, 10, 16); err == nil {
			port = strconv.FormatUint(value, 10)
		}
	case scheme == "https":
		port = "443"
	default:
		port = "80"
	}
	return sha256.Sum256([]byte(scheme + "://" + net.JoinHostPort(host, port)))
}

type cooldownReadError struct{ cause error }

func (cooldownReadError) Error() string   { return "MusicBrainz server cooldown unavailable" }
func (e cooldownReadError) Unwrap() error { return e.cause }

func (s *serverCooldowns) check(ctx context.Context, key [32]byte, repair bool) error {
	var until time.Time
	if s.store != nil {
		saved, err := s.store.MusicBrainzServerCooldown(ctx, key)
		if err != nil {
			return cooldownReadError{err}
		}
		until = saved
	}
	s.mu.Lock()
	local := s.local[key]
	s.mu.Unlock()
	if local.After(until) {
		until = local
		if repair && s.store != nil && time.Until(until) > 0 {
			// A failed or uncertain write left a newer process-local deadline.
			// Repair only this missing deadline, never repeat the HTTP request.
			if err := s.persist(ctx, key, until, false); err != nil {
				slog.WarnContext(ctx, errCooldownWrite.Error())
			}
		}
	}
	if remaining := time.Until(until); remaining > 0 {
		return &mandatoryArtistSearchRetryAfterError{err: &LookupCooldownError{Remaining: remaining}, until: until}
	}
	return nil
}

func (s *serverCooldowns) remember(key [32]byte, until time.Time) time.Time {
	now := time.Now()
	if !until.After(now) {
		return time.Time{}
	}
	// Close admission immediately, including while the durable write is in flight.
	s.mu.Lock()
	if s.local == nil {
		s.local = make(map[[32]byte]time.Time)
	}
	for server, deadline := range s.local {
		if !deadline.After(now) {
			delete(s.local, server)
		}
	}
	if until.After(s.local[key]) {
		s.local[key] = until
	} else {
		until = s.local[key]
	}
	s.mu.Unlock()
	return until
}

func (s *serverCooldowns) persist(ctx context.Context, key [32]byte, until time.Time, synchronous bool) error {
	if s.store != nil && !until.IsZero() {
		const budget = 5 * time.Second
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
		defer cancel()
		if synchronous {
			// No journal transaction will repeat GREATEST for this caller.
			// Reserve time for a second write even if the first times out.
			for range 2 {
				attempt, stop := context.WithTimeout(writeCtx, budget/2)
				err := s.store.ExtendMusicBrainzServerCooldown(attempt, key, until)
				stop()
				if err == nil {
					return nil
				}
			}
			return errCooldownWrite
		}
		if err := s.store.ExtendMusicBrainzServerCooldown(writeCtx, key, until); err != nil {
			return errCooldownWrite
		}
	}
	return nil
}
