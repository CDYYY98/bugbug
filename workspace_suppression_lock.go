package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

const workspaceSuppressionLockPrefix = "workspace-suppression:"

const supplyProductLockPrefix = "supply-product:"

func normalizeSupplyProductLockCodes(productCodes []string) []string {
	unique := make(map[string]struct{}, len(productCodes))
	for _, productCode := range productCodes {
		productCode = strings.ToLower(strings.TrimSpace(productCode))
		if productCode == "" {
			continue
		}
		unique[productCode] = struct{}{}
	}

	normalized := make([]string, 0, len(unique))
	for productCode := range unique {
		normalized = append(normalized, productCode)
	}
	sort.Strings(normalized)
	return normalized
}

func supplyProductAdvisoryLockKey(productCode string) string {
	return supplyProductLockPrefix + strings.ToLower(strings.TrimSpace(productCode))
}

// Legacy selection takes the exclusive form across workspace enumeration and
// unit selection. Ingest and suppression take the shared form before their
// workspace locks, so they stay parallel with each other but cannot cross that
// enumeration window.
func lockSupplyProductsTx(ctx context.Context, tx pgx.Tx, productCodes []string) error {
	for _, productCode := range normalizeSupplyProductLockCodes(productCodes) {
		lockKey := supplyProductAdvisoryLockKey(productCode)
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lockKey); err != nil {
			return fmt.Errorf("lock supply product %s: %w", productCode, err)
		}
	}
	return nil
}

func lockSupplyProductsSharedTx(ctx context.Context, tx pgx.Tx, productCodes []string) error {
	for _, productCode := range normalizeSupplyProductLockCodes(productCodes) {
		lockKey := supplyProductAdvisoryLockKey(productCode)
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1,0))`, lockKey); err != nil {
			return fmt.Errorf("lock shared supply product %s: %w", productCode, err)
		}
	}
	return nil
}

func lockWorkspaceSupplyProductsTx(ctx context.Context, tx pgx.Tx, workspaceID string) error {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if workspaceID == "" {
		return nil
	}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT lower(btrim(unit.capability_code))
		FROM supply_units unit
		JOIN supply_identities identity ON identity.id=unit.identity_id
		WHERE lower(btrim(COALESCE(identity.workspace_external_id,'')))=$1
		  AND NULLIF(btrim(unit.capability_code),'') IS NOT NULL
		ORDER BY 1`, workspaceID)
	if err != nil {
		return fmt.Errorf("load workspace supply products: %w", err)
	}
	productCodes := make([]string, 0, 4)
	for rows.Next() {
		var productCode string
		if err := rows.Scan(&productCode); err != nil {
			rows.Close()
			return fmt.Errorf("scan workspace supply product: %w", err)
		}
		productCodes = append(productCodes, productCode)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read workspace supply products: %w", err)
	}
	return lockSupplyProductsSharedTx(ctx, tx, productCodes)
}

func normalizeWorkspaceSuppressionLockIDs(workspaceIDs []string) []string {
	unique := make(map[string]struct{}, len(workspaceIDs))
	for _, workspaceID := range workspaceIDs {
		workspaceID = normalizeHubWorkspaceID(workspaceID)
		if workspaceID == "" {
			continue
		}
		unique[workspaceID] = struct{}{}
	}

	normalized := make([]string, 0, len(unique))
	for workspaceID := range unique {
		normalized = append(normalized, workspaceID)
	}
	sort.Strings(normalized)
	return normalized
}

func workspaceSuppressionAdvisoryLockKey(workspaceID string) string {
	return workspaceSuppressionLockPrefix + normalizeHubWorkspaceID(workspaceID)
}

func lockWorkspaceSuppressionsTx(ctx context.Context, tx pgx.Tx, workspaceIDs []string) error {
	for _, workspaceID := range normalizeWorkspaceSuppressionLockIDs(workspaceIDs) {
		lockKey := workspaceSuppressionAdvisoryLockKey(workspaceID)
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lockKey); err != nil {
			return fmt.Errorf("lock workspace suppression %s: %w", workspaceID, err)
		}
	}
	return nil
}
