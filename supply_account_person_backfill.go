package main

import (
	"context"
	"fmt"
	"strings"
)

// EnsurePersonSub2FromLegacy copies a legacy workspace-only Redis hash into the
// person-scoped key when missing. Refuse to copy when the legacy hash is tagged
// to a different email.
func (s *Store) EnsurePersonSub2FromLegacy(ctx context.Context, workspaceID, email string) (copied bool, err error) {
	if s == nil || s.client == nil {
		return false, nil
	}
	workspaceID = strings.TrimSpace(workspaceID)
	email = strings.ToLower(strings.TrimSpace(email))
	if workspaceID == "" || email == "" {
		return false, nil
	}
	personKey := s.key("sub2:workspace:" + workspaceID + sub2PersonEmailMarker + email)
	personFields, err := s.client.HGetAll(ctx, personKey).Result()
	if err != nil {
		return false, err
	}
	if personFields["account_cipher"] != "" {
		return false, nil
	}
	legacyFields, err := s.client.HGetAll(ctx, s.key("sub2:workspace:"+workspaceID)).Result()
	if err != nil {
		return false, err
	}
	if legacyFields["account_cipher"] == "" {
		return false, nil
	}
	stored := strings.ToLower(strings.TrimSpace(legacyFields["email"]))
	if stored != "" && stored != email {
		return false, nil
	}
	values := make(map[string]any, len(legacyFields)+2)
	for key, value := range legacyFields {
		values[key] = value
	}
	values["workspace_id"] = workspaceID
	values["email"] = email
	if err := s.client.HSet(ctx, personKey, values).Err(); err != nil {
		return false, err
	}
	return true, nil
}

func BackfillPersonSub2Secrets(ctx context.Context, database *SupplyPostgres, store *Store) (int, error) {
	if database == nil || database.pool == nil || store == nil {
		return 0, nil
	}
	rows, err := database.pool.Query(ctx, `
		SELECT DISTINCT identity.workspace_external_id, identity.canonical_email_normalized
		FROM supply_identities identity
		WHERE identity.status <> 'retired'
		  AND identity.workspace_external_id IS NOT NULL
		  AND BTRIM(identity.workspace_external_id) <> ''
		  AND identity.canonical_email_normalized IS NOT NULL
		  AND BTRIM(identity.canonical_email_normalized) <> ''`)
	if err != nil {
		return 0, fmt.Errorf("list identities for person secret backfill: %w", err)
	}
	defer rows.Close()
	copied := 0
	for rows.Next() {
		var workspaceID, email string
		if err := rows.Scan(&workspaceID, &email); err != nil {
			return copied, err
		}
		ok, err := store.EnsurePersonSub2FromLegacy(ctx, workspaceID, email)
		if err != nil {
			return copied, fmt.Errorf("backfill %s/%s: %w", workspaceID, email, err)
		}
		if ok {
			copied++
		}
	}
	return copied, rows.Err()
}
