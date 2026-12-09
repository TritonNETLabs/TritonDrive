package server

import (
	"context"
	"errors"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/observability"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// Accounts' daily traffic (ADR-0037): the metrics' daily counter, saved to
// the system database every minute and when the server closes, so a
// restart loses at most a minute of it.

const trafficSaveEvery = time.Minute

// maxTrafficDays bounds the history one request may ask for.
const maxTrafficDays = 3660

// trafficStore keeps daily counts in the system database.
type trafficStore struct{ s *Server }

func (t trafficStore) AddTraffic(ctx context.Context, rows []observability.TrafficRow) error {
	return t.s.update(ctx, func(tx systemstore.Tx) error {
		for _, r := range rows {
			if err := tx.AddTraffic(r.Account, r.Day, toTraffic(r.DayCounts)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (t trafficStore) TrafficOn(ctx context.Context, day string) (map[string]observability.DayCounts, error) {
	out := map[string]observability.DayCounts{}
	err := t.s.view(ctx, func(tx systemstore.Tx) error {
		all, err := tx.TrafficOn(day)
		for name, tr := range all {
			out[name] = fromTraffic(tr)
		}
		return err
	})
	return out, err
}

func toTraffic(c observability.DayCounts) systemstore.Traffic {
	return systemstore.Traffic{BytesUp: c.BytesUp, BytesDown: c.BytesDown, UpkeepUp: c.UpkeepUp, UpkeepDown: c.UpkeepDown,
		DataUp: c.DataUp, DataUpNs: c.DataUpNs, DataDown: c.DataDown, DataDownNs: c.DataDownNs,
		Requests: c.Requests, Errors: c.Errors, Throttled: c.Throttled}
}

func fromTraffic(t systemstore.Traffic) observability.DayCounts {
	return observability.DayCounts{BytesUp: t.BytesUp, BytesDown: t.BytesDown, UpkeepUp: t.UpkeepUp, UpkeepDown: t.UpkeepDown,
		DataUp: t.DataUp, DataUpNs: t.DataUpNs, DataDown: t.DataDown, DataDownNs: t.DataDownNs,
		Requests: t.Requests, Errors: t.Errors, Throttled: t.Throttled}
}

// startTraffic loads today's counts and saves new ones every minute until
// the server closes.
func (s *Server) startTraffic(ctx context.Context) {
	if err := s.metrics.Daily.Load(ctx, trafficStore{s}); err != nil {
		s.log.Warn("reading today's account traffic failed; today's counts start again", "err", err)
	}
	s.trafficDone = make(chan struct{})
	go func() {
		defer close(s.trafficDone)
		t := time.NewTicker(trafficSaveEvery)
		defer t.Stop()
		for {
			select {
			case <-s.bg.Done():
				return
			case <-t.C:
				if err := s.metrics.Daily.Flush(s.bg, trafficStore{s}); err != nil && !errors.Is(err, context.Canceled) {
					s.log.Warn("saving account traffic failed; it is tried again", "err", err)
				}
			}
		}
	}()
}

// closeTraffic saves what is left. The server's context is done by now.
func (s *Server) closeTraffic() error {
	if s.trafficDone != nil {
		<-s.trafficDone
	}
	return s.metrics.Daily.Flush(context.Background(), trafficStore{s})
}

// Traffic returns an account's traffic on each of the last days UTC days,
// today included, oldest first.
func (s *Server) Traffic(ctx context.Context, name string, days int) ([]observability.Day, error) {
	if days < 1 || days > maxTrafficDays {
		return nil, invalid("days must be 1 to %d", maxTrafficDays)
	}
	if _, err := s.accountRow(ctx, name); err != nil {
		return nil, err
	}
	now := s.now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	first := today.AddDate(0, 0, -(days - 1))
	byDay := map[string]observability.DayCounts{}
	err := s.view(ctx, func(tx systemstore.Tx) error {
		rows, err := tx.TrafficOf(name, observability.DayOf(first), observability.DayOf(today))
		for _, r := range rows {
			byDay[r.Day] = fromTraffic(r.Traffic)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	for day, c := range s.metrics.Daily.Unsaved(name) {
		sum := byDay[day]
		sum.Add(c)
		byDay[day] = sum
	}
	out := make([]observability.Day, days)
	for i := range out {
		day := observability.DayOf(first.AddDate(0, 0, i))
		out[i] = byDay[day].Day(day)
	}
	return out, nil
}
