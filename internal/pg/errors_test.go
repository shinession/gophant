package pg

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestIsRetryableServerErrors(t *testing.T) {
	for code, want := range map[string]bool{
		"08006": true,  // connection failure
		"40P01": true,  // deadlock
		"53300": true,  // too many connections
		"57P01": true,  // admin shutdown
		"55006": true,  // object in use (slot still active)
		"55P03": true,  // lock_timeout expired (ADD COLUMN of the applier)
		"55000": false, // object not in prerequisite state
		"42703": false, // undefined column
		"23505": false, // unique violation
		"42501": false, // insufficient privilege
	} {
		err := fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: code})
		if got := IsRetryable(err); got != want {
			t.Errorf("IsRetryable(%s) = %v, want %v", code, got, want)
		}
	}
}
