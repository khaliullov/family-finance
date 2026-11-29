package api

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/database"
)

// CategoryRecord is the read-only persistence projection for public.categories.
type CategoryRecord struct {
	ID         uuid.UUID
	FamilyID   uuid.UUID
	ParentID   *uuid.UUID
	Name       string
	Type       string
	Icon       *string
	Color      *string
	IsSystem   bool
	IsArchived bool
	ArchivedAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// CategoryListFilter constrains category queries with strictly allowlisted filters and keyset pagination.
type CategoryListFilter struct {
	Type            string // "", "expense", "income", "transfer"
	IncludeArchived bool
	Limit           int
	Cursor          *KeysetCursor
}

// CategoryReader abstracts tenant-scoped category queries so HTTP handlers remain SQL-free.
type CategoryReader interface {
	ListCategories(ctx context.Context, familyID uuid.UUID, filter CategoryListFilter) (items []CategoryRecord, hasMore bool, err error)
}

// PostgresCategoryReader executes bounded keyset-paginated reads against public.categories
// inside database.WithFamilyTx under PostgreSQL 16 RLS.
type PostgresCategoryReader struct {
	pool *pgxpool.Pool
}

// NewPostgresCategoryReader creates a tenant-scoped CategoryReader backed by pgxpool.
func NewPostgresCategoryReader(pool *pgxpool.Pool) *PostgresCategoryReader {
	return &PostgresCategoryReader{pool: pool}
}

// ListCategories returns up to filter.Limit categories for familyID ordered deterministically
// by is_system DESC, name ASC, id ASC.
func (r *PostgresCategoryReader) ListCategories(ctx context.Context, familyID uuid.UUID, filter CategoryListFilter) ([]CategoryRecord, bool, error) {
	if r.pool == nil {
		return nil, false, ServiceUnavailable("database pool is unavailable")
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = DefaultPageLimit
	}
	if limit > MaxPageLimit {
		limit = MaxPageLimit
	}

	var records []CategoryRecord
	err := database.WithFamilyTx(ctx, r.pool, familyID, func(tx pgx.Tx) error {
		var (
			rows pgx.Rows
			err  error
		)
		fetchLimit := limit + 1

		if filter.Cursor == nil {
			rows, err = tx.Query(ctx, `
				SELECT id, family_id, parent_id, name, type, icon, color, is_system, is_archived, archived_at, created_at, updated_at
				FROM public.categories
				WHERE family_id = $1
				  AND ($2 = '' OR type = $2)
				  AND ($3::boolean OR is_archived = FALSE)
				ORDER BY is_system DESC, name ASC, id ASC
				LIMIT $4
			`, familyID, filter.Type, filter.IncludeArchived, fetchLimit)
		} else {
			if filter.Cursor.Flag == nil || filter.Cursor.Label == nil {
				return BadRequest(CodeInvalidCursor, "categories pagination cursor is missing sort key fields")
			}
			rows, err = tx.Query(ctx, `
				SELECT id, family_id, parent_id, name, type, icon, color, is_system, is_archived, archived_at, created_at, updated_at
				FROM public.categories
				WHERE family_id = $1
				  AND ($2 = '' OR type = $2)
				  AND ($3::boolean OR is_archived = FALSE)
				  AND (
				      (is_system = $4 AND (name > $5 OR (name = $5 AND id > $6)))
				      OR ($4 = TRUE AND is_system = FALSE)
				  )
				ORDER BY is_system DESC, name ASC, id ASC
				LIMIT $7
			`, familyID, filter.Type, filter.IncludeArchived, *filter.Cursor.Flag, *filter.Cursor.Label, filter.Cursor.ID, fetchLimit)
		}
		if err != nil {
			return fmt.Errorf("query categories: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var rec CategoryRecord
			if err := rows.Scan(
				&rec.ID, &rec.FamilyID, &rec.ParentID, &rec.Name, &rec.Type,
				&rec.Icon, &rec.Color, &rec.IsSystem, &rec.IsArchived, &rec.ArchivedAt,
				&rec.CreatedAt, &rec.UpdatedAt,
			); err != nil {
				return fmt.Errorf("scan category: %w", err)
			}
			records = append(records, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, false, err
	}

	hasMore := len(records) > limit
	if hasMore {
		records = records[:limit]
	}
	return records, hasMore, nil
}
