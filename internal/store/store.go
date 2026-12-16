// Package store owns the schema and every rule that decides whether provider data is applied.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"runtime"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

var (
	ErrInvalid      = errors.New("invalid")
	ErrUnknownMatch = errors.New("unknown match")
)

var statuses = map[string]bool{
	"scheduled": true, "live": true, "innings_break": true, "completed": true, "abandoned": true,
}

type Store struct {
	w *sql.DB // single connection; every transaction starts with BEGIN IMMEDIATE
	r *sql.DB // query_only readers, never blocked by the writer under WAL
}

// Open creates or opens the database at path and applies the schema and seed.
func Open(path string) (*Store, error) {
	const common = "?_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)"
	w, err := sql.Open("sqlite", path+common+"&_pragma=journal_mode(WAL)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	if _, err := w.Exec(schema); err != nil {
		w.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	r, err := sql.Open("sqlite", path+common+"&_pragma=query_only(1)")
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(runtime.NumCPU())
	return &Store{w: w, r: r}, nil
}

func (s *Store) Close() error {
	return errors.Join(s.r.Close(), s.w.Close())
}

// Snapshot uses pointers for required numbers so a missing field is not read as 0.
type Snapshot struct {
	Sequence *int64 `json:"sequence"`
	Revision *int64 `json:"revision"`
	Status   string `json:"status"`
	Innings  *int64 `json:"innings"`
	Runs     *int64 `json:"runs"`
	Wickets  *int64 `json:"wickets"`
	Overs    string `json:"overs"`
	AsOf     string `json:"asOf"`
}

func (s *Snapshot) validate() error {
	switch {
	case s.Sequence == nil || *s.Sequence < 0:
		return invalid("snapshot.sequence must be a non-negative integer")
	case s.Revision == nil || *s.Revision < 1:
		return invalid("snapshot.revision must be an integer of at least 1")
	case !statuses[s.Status]:
		return invalid(fmt.Sprintf("snapshot.status %q is not a known status", s.Status))
	case s.Innings == nil || *s.Innings < 1:
		return invalid("snapshot.innings must be an integer of at least 1")
	case s.Runs == nil || *s.Runs < 0:
		return invalid("snapshot.runs must be a non-negative integer")
	case s.Wickets == nil || *s.Wickets < 0:
		return invalid("snapshot.wickets must be a non-negative integer")
	case s.Overs == "":
		return invalid("snapshot.overs is required")
	}
	return nil
}

// Ball is one commentary item, used both for ingestion and in the read API.
type Ball struct {
	BallID     string `json:"ballId"`
	Sequence   *int64 `json:"sequence"`
	Revision   *int64 `json:"revision"`
	Innings    *int64 `json:"innings"`
	Over       *int64 `json:"over"`
	BallNo     *int64 `json:"ball"`
	Text       string `json:"text"`
	OccurredAt string `json:"occurredAt"`
}

func (b *Ball) validate() error {
	switch {
	case b.BallID == "":
		return invalid("commentary.ballId is required")
	case b.Sequence == nil || *b.Sequence < 0:
		return invalid("commentary.sequence must be a non-negative integer")
	case b.Revision == nil || *b.Revision < 1:
		return invalid("commentary.revision must be an integer of at least 1")
	case b.Innings == nil || *b.Innings < 1:
		return invalid("commentary.innings must be an integer of at least 1")
	case b.Over == nil || *b.Over < 0:
		return invalid("commentary.over must be a non-negative integer")
	case b.BallNo == nil || *b.BallNo < 0:
		return invalid("commentary.ball must be a non-negative integer")
	}
	return nil
}

func invalid(msg string) error { return fmt.Errorf("%w: %s", ErrInvalid, msg) }

// PushResult reports what one webhook delivery changed.
type PushResult struct {
	DeliveryID        string `json:"deliveryId"`
	Duplicate         bool   `json:"duplicate"`
	SnapshotApplied   bool   `json:"snapshotApplied"`
	CommentaryApplied bool   `json:"commentaryApplied"`
}

// ApplyPush records the delivery and its parts in one transaction; a repeated delivery id changes nothing.
func (s *Store) ApplyPush(ctx context.Context, provider, deliveryID, providerMatchID string, snap *Snapshot, ball *Ball) (PushResult, error) {
	res := PushResult{DeliveryID: deliveryID}
	if snap != nil {
		if err := snap.validate(); err != nil {
			return res, err
		}
	}
	if ball != nil {
		if err := ball.validate(); err != nil {
			return res, err
		}
	}
	matchID, err := s.matchID(ctx, provider, providerMatchID)
	if err != nil {
		return res, err
	}
	now := timestamp()
	err = s.write(ctx, func(tx *sql.Tx) error {
		n, err := execN(ctx, tx, `INSERT INTO deliveries (provider, delivery_id, received_at)
			VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, provider, deliveryID, now)
		if err != nil {
			return err
		}
		if n == 0 {
			res.Duplicate = true
			return nil
		}
		if snap != nil {
			if res.SnapshotApplied, err = upsertSnapshot(ctx, tx, matchID, provider, snap, now); err != nil {
				return err
			}
		}
		if ball != nil {
			res.CommentaryApplied, err = upsertBall(ctx, tx, matchID, provider, ball, now)
		}
		return err
	})
	return res, err
}

// ApplySnapshot applies one polled snapshot; an older or equal tuple changes nothing.
func (s *Store) ApplySnapshot(ctx context.Context, provider, providerMatchID string, snap *Snapshot) (bool, error) {
	if err := snap.validate(); err != nil {
		return false, err
	}
	matchID, err := s.matchID(ctx, provider, providerMatchID)
	if err != nil {
		return false, err
	}
	var applied bool
	err = s.write(ctx, func(tx *sql.Tx) error {
		applied, err = upsertSnapshot(ctx, tx, matchID, provider, snap, timestamp())
		return err
	})
	return applied, err
}

// ApplyCommentary applies a polled list in one transaction; one invalid item rejects the whole list.
func (s *Store) ApplyCommentary(ctx context.Context, provider, providerMatchID string, balls []Ball) (int, error) {
	for i := range balls {
		if err := balls[i].validate(); err != nil {
			return 0, fmt.Errorf("item %d: %w", i, err)
		}
	}
	matchID, err := s.matchID(ctx, provider, providerMatchID)
	if err != nil || len(balls) == 0 {
		return 0, err
	}
	changed := 0
	now := timestamp()
	err = s.write(ctx, func(tx *sql.Tx) error {
		for i := range balls {
			ok, err := upsertBall(ctx, tx, matchID, provider, &balls[i], now)
			if err != nil {
				return err
			}
			if ok {
				changed++
			}
		}
		return nil
	})
	return changed, err
}

// A higher revision replaces every field; an equal or lower one leaves the row as it is.
func upsertBall(ctx context.Context, tx *sql.Tx, matchID, provider string, b *Ball, now string) (bool, error) {
	n, err := execN(ctx, tx, `
		INSERT INTO commentary (match_id, provider, ball_id, seq, rev, innings, over_no, ball_no, text, source_time, received_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (match_id, provider, ball_id) DO UPDATE SET
			seq = excluded.seq, rev = excluded.rev, innings = excluded.innings,
			over_no = excluded.over_no, ball_no = excluded.ball_no, text = excluded.text,
			source_time = excluded.source_time, received_at = excluded.received_at
		WHERE excluded.rev > commentary.rev`,
		matchID, provider, b.BallID, *b.Sequence, *b.Revision, *b.Innings, *b.Over, *b.BallNo,
		b.Text, nullIfEmpty(b.OccurredAt), now)
	return n == 1, err
}

// The newer-tuple check and the write are one statement, so concurrent writers cannot regress it.
func upsertSnapshot(ctx context.Context, tx *sql.Tx, matchID, provider string, snap *Snapshot, now string) (bool, error) {
	n, err := execN(ctx, tx, `
		INSERT INTO snapshots (match_id, provider, seq, rev, status, innings, runs, wickets, overs, source_time, received_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (match_id, provider) DO UPDATE SET
			seq = excluded.seq, rev = excluded.rev, status = excluded.status,
			innings = excluded.innings, runs = excluded.runs, wickets = excluded.wickets,
			overs = excluded.overs, source_time = excluded.source_time, received_at = excluded.received_at
		WHERE (excluded.seq, excluded.rev) > (snapshots.seq, snapshots.rev)`,
		matchID, provider, *snap.Sequence, *snap.Revision, snap.Status,
		*snap.Innings, *snap.Runs, *snap.Wickets, snap.Overs, nullIfEmpty(snap.AsOf), now)
	return n == 1, err
}

// Score fields stay null until the serving provider has sent a snapshot.
type Score struct {
	MatchID    string  `json:"matchId"`
	Source     *string `json:"source"`
	Status     string  `json:"status"`
	Innings    *int64  `json:"innings"`
	Runs       *int64  `json:"runs"`
	Wickets    *int64  `json:"wickets"`
	Overs      *string `json:"overs"`
	AsOf       *string `json:"asOf"`
	ReceivedAt *string `json:"receivedAt"`
}

func (s *Store) Score(ctx context.Context, matchID string, src Source) (Score, error) {
	sc := Score{MatchID: matchID, Status: "scheduled"}
	err := s.read(ctx, func(tx *sql.Tx) error {
		source, err := pickSource(ctx, tx, matchID, src)
		if err != nil || source == nil {
			return err
		}
		sc.Source = source
		err = tx.QueryRowContext(ctx, `
			SELECT status, innings, runs, wickets, overs, source_time, received_at
			FROM snapshots WHERE match_id = ? AND provider = ?`, matchID, *source).
			Scan(&sc.Status, &sc.Innings, &sc.Runs, &sc.Wickets, &sc.Overs, &sc.AsOf, &sc.ReceivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return sc, err
}

type Commentary struct {
	MatchID string  `json:"matchId"`
	Source  *string `json:"source"`
	Items   []Ball  `json:"items"`
}

// Commentary lists the serving provider's balls by sequence, not by arrival.
func (s *Store) Commentary(ctx context.Context, matchID string, src Source) (Commentary, error) {
	c := Commentary{MatchID: matchID, Items: []Ball{}}
	err := s.read(ctx, func(tx *sql.Tx) error {
		source, err := pickSource(ctx, tx, matchID, src)
		if err != nil || source == nil {
			return err
		}
		c.Source = source
		rows, err := tx.QueryContext(ctx, `
			SELECT ball_id, seq, rev, innings, over_no, ball_no, text, COALESCE(source_time, '')
			FROM commentary WHERE match_id = ? AND provider = ?
			ORDER BY seq, ball_id`, matchID, *source)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b Ball
			if err := rows.Scan(&b.BallID, &b.Sequence, &b.Revision, &b.Innings, &b.Over, &b.BallNo, &b.Text, &b.OccurredAt); err != nil {
				return err
			}
			c.Items = append(c.Items, b)
		}
		return rows.Err()
	})
	return c, err
}

// Source says which provider a read serves: Override if set, otherwise the precedence rule.
type Source struct {
	Primary  string
	Override string
}

// Matches lists every configured client match id.
func (s *Store) Matches(ctx context.Context) ([]string, error) {
	return s.column(ctx, `SELECT DISTINCT match_id FROM match_map ORDER BY match_id`)
}

// ProviderMatches lists the provider's own ids for every match it is configured for.
func (s *Store) ProviderMatches(ctx context.Context, provider string) ([]string, error) {
	return s.column(ctx, `SELECT provider_match_id FROM match_map WHERE provider = ? ORDER BY 1`, provider)
}

func (s *Store) column(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// pickSource returns the primary if it has any data for the match, else another provider, else nil.
func pickSource(ctx context.Context, tx *sql.Tx, matchID string, src Source) (*string, error) {
	var known bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM match_map WHERE match_id = ?)`, matchID).Scan(&known); err != nil {
		return nil, err
	}
	if !known {
		return nil, fmt.Errorf("%w: %q", ErrUnknownMatch, matchID)
	}
	if src.Override != "" {
		return &src.Override, nil
	}
	var p string
	err := tx.QueryRowContext(ctx, `
		SELECT provider FROM (
			SELECT provider FROM snapshots WHERE match_id = ?
			UNION
			SELECT provider FROM commentary WHERE match_id = ?)
		ORDER BY provider = ? DESC, provider
		LIMIT 1`, matchID, matchID, src.Primary).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Store) matchID(ctx context.Context, provider, providerMatchID string) (string, error) {
	var id string
	err := s.r.QueryRowContext(ctx, `SELECT match_id FROM match_map WHERE provider = ? AND provider_match_id = ?`,
		provider, providerMatchID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: %s %q", ErrUnknownMatch, provider, providerMatchID)
	}
	return id, err
}

func (s *Store) write(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// read runs fn in one read transaction so all its queries see the same state.
func (s *Store) read(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.r.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

func execN(ctx context.Context, tx *sql.Tx, query string, args ...any) (int64, error) {
	r, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

func timestamp() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
