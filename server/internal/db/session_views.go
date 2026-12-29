package db

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ---- session views ----

// SessionEngagement holds read receipt and real user engagement signals for one session (#18806).
// SeenAt is zero when the row was created only by engagement tracking and has never been marked seen.
type SessionEngagement struct {
	SeenAt        time.Time
	LastOpenedAt  time.Time
	LastUserMsgAt time.Time
	OpenEMA       float64
}

// epochSeenFloor distinguishes the placeholder seen_at written by engagement-only inserts from real read receipts.
var epochSeenFloor = time.Unix(86400, 0).UTC()

// MarkSeen records that the user looked at a session now. It intentionally never mutates engagement columns
// (last_opened_at, last_user_msg_at, open_ema) so bulk "Mark all as read" cannot pollute LRU ranking.
func (d *DB) MarkSeen(ctx context.Context, machine, session string, at time.Time) error {
	_, err := d.pool.Exec(ctx, `INSERT INTO session_views (machine_id, session_id, seen_at) VALUES ($1, $2, $3)
		ON CONFLICT (machine_id, session_id) DO UPDATE SET seen_at = GREATEST(session_views.seen_at, $3)`, machine, session, at)
	return err
}

// RecordSessionOpened updates last_opened_at and open_ema for a session opened by a full-access client.
// On insert it uses epoch as seen_at so SeenTimes does not treat an open as a read receipt; on conflict it never
// touches seen_at or last_user_msg_at.
func (d *DB) RecordSessionOpened(ctx context.Context, machine, session string, at time.Time, openEMA float64) error {
	_, err := d.pool.Exec(ctx, `INSERT INTO session_views (machine_id, session_id, seen_at, last_opened_at, open_ema)
		VALUES ($1, $2, TIMESTAMPTZ '1970-01-01 00:00:00+00', $3, $4)
		ON CONFLICT (machine_id, session_id) DO UPDATE SET
			last_opened_at = GREATEST(COALESCE(session_views.last_opened_at, TIMESTAMPTZ '1970-01-01 00:00:00+00'), $3),
			open_ema = CASE
				WHEN session_views.last_opened_at IS NULL OR $3 >= session_views.last_opened_at THEN $4
				ELSE session_views.open_ema
			END`, machine, session, at, openEMA)
	return err
}

// RecordSessionUserMessage updates last_user_msg_at and last_opened_at when the user sends a message or resolves
// an interaction card. It never touches seen_at or open_ema on conflict.
func (d *DB) RecordSessionUserMessage(ctx context.Context, machine, session string, at time.Time) error {
	_, err := d.pool.Exec(ctx, `INSERT INTO session_views (machine_id, session_id, seen_at, last_opened_at, last_user_msg_at)
		VALUES ($1, $2, TIMESTAMPTZ '1970-01-01 00:00:00+00', $3, $3)
		ON CONFLICT (machine_id, session_id) DO UPDATE SET
			last_opened_at = GREATEST(COALESCE(session_views.last_opened_at, TIMESTAMPTZ '1970-01-01 00:00:00+00'), $3),
			last_user_msg_at = GREATEST(COALESCE(session_views.last_user_msg_at, TIMESTAMPTZ '1970-01-01 00:00:00+00'), $3)`, machine, session, at)
	return err
}

// seenTimesSQL reads the recent views through session_views_seen; the table keeps every session ever viewed.
const seenTimesSQL = `SELECT machine_id, session_id, seen_at FROM session_views WHERE seen_at > now() - interval '30 days'`

// SeenTimes returns when each session was last looked at (last 30 days).
func (d *DB) SeenTimes(ctx context.Context) (map[[2]string]time.Time, error) {
	rows, err := d.pool.Query(ctx, seenTimesSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]time.Time{}
	for rows.Next() {
		var m, s string
		var t time.Time
		if err := rows.Scan(&m, &s, &t); err != nil {
			return nil, err
		}
		out[[2]string{m, s}] = t
	}
	return out, rows.Err()
}

const sessionEngagementsSQL = `SELECT machine_id, session_id, seen_at, last_opened_at, last_user_msg_at, open_ema
	FROM session_views
	WHERE seen_at > now() - interval '30 days'
	   OR last_opened_at > now() - interval '30 days'
	   OR last_user_msg_at > now() - interval '30 days'`

// SessionEngagements returns seen and user engagement timestamps (last 30 days) for Highlights ranking.
func (d *DB) SessionEngagements(ctx context.Context) (map[[2]string]SessionEngagement, error) {
	rows, err := d.pool.Query(ctx, sessionEngagementsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]SessionEngagement{}
	for rows.Next() {
		var m, s string
		var seenAt time.Time
		var openedAt, msgAt *time.Time
		var openEMA float64
		if err := rows.Scan(&m, &s, &seenAt, &openedAt, &msgAt, &openEMA); err != nil {
			return nil, err
		}
		rec := SessionEngagement{OpenEMA: openEMA}
		if seenAt.After(epochSeenFloor) {
			rec.SeenAt = seenAt
		}
		if openedAt != nil {
			rec.LastOpenedAt = *openedAt
		}
		if msgAt != nil {
			rec.LastUserMsgAt = *msgAt
		}
		out[[2]string{m, s}] = rec
	}
	return out, rows.Err()
}

// LastUserMessageAt returns the durable owner-message time for one conversation. Unlike the
// highlight projection this row has no 30-day or presence-window cutoff. found is false for a
// conversation with no recorded owner message; a database error is returned to the caller.
func (d *DB) LastUserMessageAt(ctx context.Context, machine, session string) (at time.Time, found bool, err error) {
	var recordedAt *time.Time
	err = d.pool.QueryRow(ctx, `SELECT last_user_msg_at FROM session_views
		WHERE machine_id = $1 AND session_id = $2`, machine, session).Scan(&recordedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	if recordedAt == nil {
		return time.Time{}, false, nil
	}
	return *recordedAt, !recordedAt.IsZero(), nil
}
