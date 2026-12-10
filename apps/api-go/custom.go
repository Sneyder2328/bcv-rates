package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"

	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type customRate struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Rate    string `json:"rate"`
	Created string `json:"createdAt"`
	Updated string `json:"updatedAt"`
}

const customColumns = `id,label,trim_scale(rate)::text,"createdAt","updatedAt"`

type scanner interface{ Scan(...any) error }

func scanCustom(row scanner) (customRate, error) {
	var item customRate
	var created, updated time.Time
	err := row.Scan(&item.ID, &item.Label, &item.Rate, &created, &updated)
	if err == nil {
		item.Rate = rateString(item.Rate)
		item.Created = iso(created)
		item.Updated = iso(updated)
	}
	return item, err
}

var decimalNumber = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)
var prefixedInteger = regexp.MustCompile(`^0(?:[xX][0-9a-fA-F]+|[oO][0-7]+|[bB][01]+)$`)

// Match the existing API's Number conversion before the NUMERIC(20,10) write.
func amount(raw string) (string, error) {
	text := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == '\uFEFF' {
			return -1
		}
		return r
	}, raw)
	if strings.LastIndex(text, ",") > strings.LastIndex(text, ".") {
		text = strings.ReplaceAll(text, ".", "")
		text = strings.Replace(text, ",", ".", 1)
	} else {
		text = strings.ReplaceAll(text, ",", "")
	}
	var n float64
	switch {
	case decimalNumber.MatchString(text):
		n, _ = strconv.ParseFloat(text, 64)
	case prefixedInteger.MatchString(text):
		integer, _ := new(big.Int).SetString(text, 0)
		n, _ = integer.Float64()
	case text == "Infinity" || text == "+Infinity":
		n = math.Inf(1)
	default:
		return "", invalid("Invalid rate value")
	}
	if n <= 0 {
		return "", invalid("Invalid rate value")
	}
	if math.IsInf(n, 1) {
		return "Infinity", nil
	}
	return strconv.FormatFloat(n, 'f', -1, 64), nil
}

func customError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return missing()
	}
	var dbErr *pgconn.PgError
	if errors.As(err, &dbErr) && dbErr.Code == "23505" {
		return fault{409, "CONFLICT", -32009, "You already have a custom rate with that label."}
	}
	return err
}

func maxRates() int {
	max := envInt("CUSTOM_RATES_MAX_PER_USER", 10)
	if max == 0 {
		return 10
	}
	return max
}
func (s *service) customList(ctx context.Context, u identity, _ arguments) (any, error) {
	rows, err := s.db.Query(ctx, `SELECT `+customColumns+` FROM "UserCustomRate" WHERE "userId"=$1 ORDER BY label`, u.uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []customRate{}
	for rows.Next() {
		item, err := scanCustom(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return map[string]any{"items": items, "maxPerUser": maxRates()}, rows.Err()
}
func (s *service) customCreate(ctx context.Context, u identity, input arguments) (any, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// Serialize the count and insert for simultaneous creates by the same user.
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", u.uid); err != nil {
		return nil, err
	}
	var count int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM "UserCustomRate" WHERE "userId"=$1`, u.uid).Scan(&count); err != nil {
		return nil, err
	}
	max := maxRates()
	if count >= max {
		return nil, forbidden(fmt.Sprintf("You can only save up to %d custom rates.", max))
	}
	rate, err := amount(*input.rate)
	if err != nil {
		return nil, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return nil, err
	}
	item, err := scanCustom(tx.QueryRow(ctx, `INSERT INTO "UserCustomRate" (id,"userId",label,rate,"updatedAt") VALUES ($1,$2,$3,$4::text::numeric,now()) RETURNING `+customColumns, id.String(), u.uid, input.label, rate))
	if err != nil {
		return nil, customError(err)
	}
	return item, tx.Commit(ctx)
}
func (s *service) customUpdate(ctx context.Context, u identity, input arguments) (any, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var exists int
	if err = tx.QueryRow(ctx, `SELECT 1 FROM "UserCustomRate" WHERE id=$1 AND "userId"=$2 FOR UPDATE`, input.id, u.uid).Scan(&exists); err != nil {
		return nil, customError(err)
	}
	var rate *string
	if input.rate != nil {
		value, err := amount(*input.rate)
		if err != nil {
			return nil, err
		}
		rate = &value
	}
	item, err := scanCustom(tx.QueryRow(ctx, `UPDATE "UserCustomRate" SET label=coalesce($3,label),rate=coalesce($4::text::numeric,rate),"updatedAt"=clock_timestamp() WHERE id=$1 AND "userId"=$2 RETURNING `+customColumns, input.id, u.uid, input.label, rate))
	if err != nil {
		return nil, customError(err)
	}
	return item, tx.Commit(ctx)
}
func (s *service) customDelete(ctx context.Context, u identity, input arguments) (any, error) {
	tag, err := s.db.Exec(ctx, `DELETE FROM "UserCustomRate" WHERE id=$1 AND "userId"=$2`, input.id, u.uid)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, missing()
	}
	return map[string]bool{"ok": true}, nil
}
func (s *service) deleteAccount(ctx context.Context, u identity, _ arguments) (any, error) {
	_, err := s.db.Exec(ctx, `DELETE FROM "UserCustomRate" WHERE "userId"=$1`, u.uid)
	return map[string]bool{"ok": true}, err
}
