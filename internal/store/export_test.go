package store

import "context"

// Test hooks: run raw SQL inside a scoped transaction, to prove that
// row-level security holds even for queries that forget a WHERE clause.

func (c *ClientTx) CountForTest(ctx context.Context, query string, args ...any) (int, error) {
	var n int
	err := c.q.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

func (c *ClientTx) ExecForTest(ctx context.Context, query string, args ...any) error {
	_, err := c.q.ExecContext(ctx, query, args...)
	return err
}

func (db *DB) CountUnscopedForTest(ctx context.Context, query string) (int, error) {
	var n int
	err := db.sql.QueryRowContext(ctx, query).Scan(&n)
	return n, err
}

func (s *SystemTx) ExecForTest(ctx context.Context, query string, args ...any) error {
	_, err := s.q.ExecContext(ctx, query, args...)
	return err
}
