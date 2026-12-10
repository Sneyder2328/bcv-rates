package main

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const millis = "2006-01-02T15:04:05.000Z"

func iso(t time.Time) string { return t.UTC().Format(millis) }

// Prisma serializes NUMERIC with insignificant zeroes removed and scientific
// notation below 1e-6. PostgreSQL trim_scale supplies the exact decimal digits.
func rateString(value string) string {
	digits := strings.TrimPrefix(value, "-")
	if strings.HasPrefix(digits, "0.000000") {
		significant := strings.TrimLeft(digits[2:], "0")
		if significant != "" {
			exponent := len(digits) - 1 - len(significant)
			mantissa := significant[:1]
			if len(significant) > 1 {
				mantissa += "." + significant[1:]
			}
			if value[0] == '-' {
				mantissa = "-" + mantissa
			}
			return mantissa + "e-" + strconv.Itoa(exponent)
		}
	}
	return value
}

type snapshot struct {
	Rate      string `json:"rate"`
	ValidAt   string `json:"validAt"`
	FetchedAt string `json:"fetchedAt"`
}
type rateView struct {
	snapshot
	Previous *string   `json:"previousRate"`
	Next     *snapshot `json:"nextPublished"`
}

func readSnapshot(row pgx.Row) (*snapshot, error) {
	var value string
	var date, fetched time.Time
	err := row.Scan(&value, &date, &fetched)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &snapshot{rateString(value), iso(date), iso(fetched)}, nil
}

func (s *service) rates(ctx context.Context, cutoff time.Time, latest bool) (any, error) {
	// These fragments are selected exclusively from schema constants.
	table, column := "\"HistoricalExchangeRate\"", "date"
	if latest {
		table, column = "\"ExchangeRate\"", "\"validAt\""
	}
	selectRate := "SELECT trim_scale(rate)::text," + column + ",\"fetchedAt\" FROM " + table + " WHERE currency=$1 AND " + column
	result := map[string]*rateView{}
	for _, currency := range []string{"USD", "EUR"} {
		current, err := readSnapshot(s.db.QueryRow(ctx, selectRate+" <= $2 ORDER BY "+column+" DESC, \"fetchedAt\" DESC LIMIT 1", currency, cutoff))
		if err != nil {
			return nil, err
		}
		if current == nil {
			result[currency] = nil
			continue
		}
		next, err := readSnapshot(s.db.QueryRow(ctx, selectRate+" > $2 ORDER BY "+column+" ASC, \"fetchedAt\" DESC LIMIT 1", currency, cutoff))
		if err != nil {
			return nil, err
		}
		var prev *string
		err = s.db.QueryRow(ctx, `SELECT trim_scale(rate)::text FROM "HistoricalExchangeRate" WHERE currency=$1 AND date <= $2::date ORDER BY date DESC, "fetchedAt" DESC LIMIT 1 OFFSET 1`, currency, current.ValidAt[:10]).Scan(&prev)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if prev != nil {
			*prev = rateString(*prev)
		}
		result[currency] = &rateView{*current, prev, next}
	}
	return result, nil
}

func (s *service) byDate(ctx context.Context, _ identity, input arguments) (any, error) {
	return s.rates(ctx, input.date, false)
}

func (s *service) latest(ctx context.Context, user identity, _ arguments) (any, error) {
	if os.Getenv("GET_LATEST_REQUIRE_SERVER_KEY") == "true" && !user.trusted {
		return nil, fault{401, "UNAUTHORIZED", -32001, "Trusted server key is required for getLatest."}
	}
	zone, err := time.LoadLocation("America/Caracas")
	if err != nil {
		return nil, err
	}
	today := s.clock().In(zone)
	end := time.Date(today.Year(), today.Month(), today.Day()+1, 0, 0, 0, 0, zone).Add(-time.Millisecond)
	return s.rates(ctx, end.UTC(), true)
}

func (s *service) history(ctx context.Context, user identity, input arguments) (any, error) {
	currency, limit := input.currency, input.limit
	if user.uid == "" && currency != "USD" {
		return nil, forbidden("Trusted server access is limited to USD history.")
	}
	rows, err := s.db.Query(ctx, `SELECT date,trim_scale(rate)::text FROM "HistoricalExchangeRate" WHERE currency=$1 ORDER BY date DESC LIMIT $2`, currency, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]string{}
	for rows.Next() {
		var date time.Time
		var rate string
		if err = rows.Scan(&date, &rate); err != nil {
			return nil, err
		}
		out = append(out, map[string]string{"date": iso(date), "rate": rateString(rate)})
	}
	return out, rows.Err()
}
