package feedback

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
)

// LookupHostFact reads one receipt within the authenticated project.
func LookupHostFact(ctx context.Context, identity HostIdentity, id string) (Fact, bool, error) {
	return lookupHostFact(ctx, identity, "SELECT payload FROM receipts WHERE id=?", id)
}

// LookupHostHandling returns the original acceptance or transfer that established a handling.
func LookupHostHandling(ctx context.Context, identity HostIdentity, id string) (Fact, bool, error) {
	if !tokens(id) {
		return Fact{}, false, ErrInvalid
	}
	return lookupHostFact(ctx, identity,
		"SELECT payload FROM receipts JOIN claims ON receipts.id=claims.event_id WHERE claims.key=?",
		claimKey("handling", id))
}

func lookupHostFact(ctx context.Context, identity HostIdentity, query, key string) (Fact, bool, error) {
	if key == "" {
		return Fact{}, false, ErrInvalid
	}
	path := os.Getenv(HostConfigEnv)
	reg, _, err := findHost(ctx, path, identity, "")
	if err != nil {
		return Fact{}, false, err
	}
	store, err := openGrant(ctx, path, identity, reg, Read)
	if err != nil {
		return Fact{}, false, err
	}
	defer store.Close()
	f, found, err := storedFact(ctx, store.db, query, key)
	if err != nil {
		return Fact{}, false, err
	}
	if err := store.authorize(ctx, Read); err != nil {
		return Fact{}, false, err
	}
	return f, found, nil
}

func storedFact(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, query, key string) (Fact, bool, error) {
	var raw []byte
	err := q.QueryRowContext(ctx, query, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Fact{}, false, nil
	}
	var f Fact
	if err != nil || json.Unmarshal(raw, &f) != nil {
		return Fact{}, false, ErrInvalid
	}
	return f, true, nil
}
