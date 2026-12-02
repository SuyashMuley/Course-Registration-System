package strategy

import (
	"context"
	"errors"

	"github.com/SuyashMuley/Course-Registration-System/internal/waitlist"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Locking is the pessimistic strategy: lock the section row with SELECT ... FOR UPDATE,
// check the count in Go, then write, all in one transaction. The lock makes the
// read-check-write sequence safe, because every other registration for the same section
// waits until this transaction commits.
//
// Compared with Atomic, it needs several round trips per registration (BEGIN, SELECT,
// INSERT, UPDATE, COMMIT) and holds the row lock across all of them, so it is the
// strategy that suffers most when the database is far from the app (E7) or the
// connection pool is small (E2). That difference is what E3 measures.
//
// Lock order is always section row first, then enrollments, the same order Atomic and
// waitlist.PromoteNext use, so the strategies cannot deadlock each other.
type Locking struct{ pool *pgxpool.Pool }

func NewLocking(pool *pgxpool.Pool) *Locking { return &Locking{pool: pool} }

func (l *Locking) Name() string { return "locking" }

func (l *Locking) Register(ctx context.Context, studentID, sectionID int64) error {
	return pgx.BeginFunc(ctx, l.pool, func(tx pgx.Tx) error {
		var capacity, enrolled int
		err := tx.QueryRow(ctx,
			`SELECT capacity, enrolled FROM sections WHERE id = $1 FOR UPDATE`, sectionID,
		).Scan(&capacity, &enrolled)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if enrolled >= capacity {
			return ErrSectionFull
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO enrollments (student_id, section_id) VALUES ($1, $2)`, studentID, sectionID,
		); err != nil {
			return mapPgError(err) // duplicate -> ErrAlreadyEnrolled; unknown student -> ErrNotFound
		}
		_, err = tx.Exec(ctx,
			`UPDATE sections SET enrolled = enrolled + 1 WHERE id = $1`, sectionID)
		return err
	})
}

// Drop releases the seat and promotes the next waitlisted student in the same
// transaction, like Atomic.Drop. The section row is locked first so the lock order
// matches Register.
func (l *Locking) Drop(ctx context.Context, studentID, sectionID int64) error {
	return pgx.BeginFunc(ctx, l.pool, func(tx pgx.Tx) error {
		var one int
		err := tx.QueryRow(ctx, `SELECT 1 FROM sections WHERE id = $1 FOR UPDATE`, sectionID).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotEnrolled // no such section, so the student cannot hold a seat in it
		}
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx,
			`DELETE FROM enrollments WHERE student_id = $1 AND section_id = $2`, studentID, sectionID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotEnrolled
		}
		if _, err := tx.Exec(ctx,
			`UPDATE sections SET enrolled = enrolled - 1 WHERE id = $1`, sectionID); err != nil {
			return err
		}
		_, err = waitlist.PromoteNext(ctx, tx, sectionID)
		return err
	})
}
