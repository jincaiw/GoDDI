// Package capacity records low available-address incidents at their owner.
// It does not deliver webhooks. Alertmanager consumes a single firing series
// per scope; recovery requires a positive sample from the same scope.
package capacity

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
	"github.com/jincaiw/GoDDI/internal/metrics"
)

const Interval = 30 * time.Second

type Limits struct {
	Free    int `json:"free"`
	Seconds int `json:"seconds"`
}

func ParseLimits(free, seconds string) (Limits, error) {
	l := Limits{3, 300}
	var err error
	if free != "" {
		l.Free, err = strconv.Atoi(free)
	}
	if err == nil && seconds != "" {
		l.Seconds, err = strconv.Atoi(seconds)
	}
	if err != nil || l.Free < 1 || l.Free > 1<<31-1 || l.Seconds < 0 || l.Seconds > 86400 {
		return Limits{}, fmt.Errorf("invalid DHCP pool threshold or duration")
	}
	return l, nil
}

type Incident struct {
	ID        string     `json:"id"`
	Scope     string     `json:"scope_id"`
	Name      string     `json:"name"`
	FirstLow  time.Time  `json:"first_low"`
	Fired     time.Time  `json:"fired"`
	Limits    Limits     `json:"limits"`
	AtStart   int        `json:"at_start"`
	Recovered *time.Time `json:"recovered,omitempty"`
	AtEnd     *int       `json:"at_end,omitempty"`
	Stale     bool       `json:"stale"`
}
type Report struct {
	Limits    Limits     `json:"limits"`
	Observed  *time.Time `json:"observed,omitempty"`
	Stale     bool       `json:"stale"`
	Incidents []Incident `json:"incidents"`
}
type Monitor struct {
	db        *sql.DB
	limits    Limits
	mu        sync.Mutex
	since     map[string]time.Time
	measured  time.Time
	failed    bool
	available map[string]bool
}

func New(db *sql.DB, l Limits) *Monitor {
	return &Monitor{db: db, limits: l, since: make(map[string]time.Time), failed: true}
}

func (m *Monitor) Run(ctx context.Context) {
	source := lease.NewManager(m.db)
	tick := time.NewTicker(Interval)
	defer tick.Stop()
	for ctx.Err() == nil {
		samples, err := source.ScopeUtilization()
		if err == nil {
			err = m.sample(ctx, time.Now().UTC(), samples)
		}
		if err != nil && ctx.Err() == nil {
			m.mu.Lock()
			m.failed = true
			m.mu.Unlock()
			slog.Warn("DHCP pool incident sampling failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (m *Monitor) sample(ctx context.Context, now time.Time, usage []lease.ScopeUsage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failed || now.Sub(m.measured) > 2*Interval || now.Before(m.measured) {
		m.since = make(map[string]time.Time)
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, "SELECT scope_id,threshold FROM dhcp_pool_incidents WHERE recovered IS NULL")
	if err != nil {
		return err
	}
	defer rows.Close()
	open := map[string]int{}
	for rows.Next() {
		var scope string
		var threshold int
		if err := rows.Scan(&scope, &threshold); err != nil {
			return err
		}
		open[scope] = threshold
	}
	if err := rows.Err(); err != nil {
		return err
	}
	next := map[string]time.Time{}
	seen := map[string]bool{}
	closed := []string{}
	for _, u := range usage {
		if u.Pool <= 0 || u.Held < 0 || u.Held > u.Pool {
			continue
		}
		seen[u.Scope] = true
		free := u.Pool - u.Held
		if threshold, ok := open[u.Scope]; ok {
			if free < max(threshold, m.limits.Free) {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE dhcp_pool_incidents SET recovered=?,free_at_end=? WHERE scope_id=? AND recovered IS NULL`, now.Unix(), free, u.Scope); err != nil {
				return err
			}
			delete(open, u.Scope)
			closed = append(closed, u.Scope)
			continue
		}
		if free >= m.limits.Free {
			continue
		}
		low, ok := m.since[u.Scope]
		if !ok {
			low = now
		}
		if now.Sub(low) < time.Duration(m.limits.Seconds)*time.Second {
			next[u.Scope] = low
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO dhcp_pool_incidents
        (id,scope_id,scope_name,first_low,fired,threshold,delay_seconds,free_at_start) VALUES(?,?,?,?,?,?,?,?)`,
			uuid.NewString(), u.Scope, u.Name, low.Unix(), now.Unix(), m.limits.Free, m.limits.Seconds, free); err != nil {
			return err
		}
		open[u.Scope] = m.limits.Free
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for scope := range open {
		metrics.DHCPPoolIncident.WithLabelValues(scope).Set(1)
	}
	for _, scope := range closed {
		metrics.DHCPPoolIncident.DeleteLabelValues(scope)
	}
	m.measured, m.failed, m.available, m.since = now, false, seen, next
	return nil
}

func (m *Monitor) Read(ctx context.Context) (Report, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := Report{Limits: m.limits, Stale: m.failed || time.Since(m.measured) > 2*Interval, Incidents: []Incident{}}
	if !m.measured.IsZero() {
		last := m.measured
		result.Observed = &last
	}
	rows, err := m.db.QueryContext(ctx, `SELECT id,scope_id,scope_name,first_low,fired,threshold,delay_seconds,free_at_start,recovered,free_at_end
    FROM dhcp_pool_incidents WHERE recovered IS NULL OR id IN (SELECT id FROM dhcp_pool_incidents WHERE recovered IS NOT NULL ORDER BY fired DESC LIMIT 50)
    ORDER BY recovered IS NOT NULL,fired DESC`)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var i Incident
		var low, fired int64
		var recovered sql.NullInt64
		if err := rows.Scan(&i.ID, &i.Scope, &i.Name, &low, &fired, &i.Limits.Free, &i.Limits.Seconds, &i.AtStart, &recovered, &i.AtEnd); err != nil {
			return result, err
		}
		i.FirstLow = time.Unix(low, 0).UTC()
		i.Fired = time.Unix(fired, 0).UTC()
		if recovered.Valid {
			when := time.Unix(recovered.Int64, 0).UTC()
			i.Recovered = &when
		} else {
			i.Stale = result.Stale || !m.available[i.Scope]
		}
		result.Incidents = append(result.Incidents, i)
	}
	return result, rows.Err()
}
