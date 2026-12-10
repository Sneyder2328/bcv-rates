package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

func parseCSVRow(values map[string]string) (publication, error) {
	currency := strings.ToUpper(strings.TrimSpace(values["moneda"]))
	if currency != "USD" && currency != "EUR" {
		return publication{}, fmt.Errorf("unsupported currency %q", currency)
	}
	valid, err := time.Parse(time.DateOnly, values["fecha_valor"])
	if err != nil {
		return publication{}, err
	}
	rate, err := decimal.NewFromString(strings.TrimSpace(values["bs_por_moneda_venta"]))
	if err != nil {
		return publication{}, err
	}
	published := strings.TrimSpace(values["publicado_en"])
	if published == "" {
		published = values["fecha_operacion"] + " 12:00:00"
	}
	fetched, err := time.Parse(time.RFC3339, strings.Replace(published, " ", "T", 1)+"-04:00")
	if err != nil {
		return publication{}, err
	}
	return publication{currency, rate.String(), valid.UTC(), fetched.UTC()}, nil
}

func (s *service) importCSV(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("import-historical", flag.ContinueOnError)
	file := flags.String("file", "apps/api/data/bcv_usd_ves_historico.csv", "historical CSV path")
	replace := flags.Bool("replace", false, "replace USD and EUR history and current rates")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return errors.New("unexpected argument " + flags.Arg(0))
	}
	source, err := os.Open(*file)
	if err != nil {
		return err
	}
	defer source.Close()
	reader := csv.NewReader(source)
	headers, err := reader.Read()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	latest := map[string]publication{}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	count := 0
	for {
		row, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		values := map[string]string{}
		for i, header := range headers {
			values[strings.TrimSpace(header)] = row[i]
		}
		record, err := parseCSVRow(values)
		if err != nil {
			return fmt.Errorf("CSV row %d: %w", count+2, err)
		}
		if count == 0 && *replace {
			for _, query := range []string{`DELETE FROM "HistoricalExchangeRate" WHERE currency IN ('USD','EUR')`, `DELETE FROM "ExchangeRate" WHERE currency IN ('USD','EUR')`} {
				if _, err = tx.Exec(ctx, query); err != nil {
					return err
				}
			}
		}
		if _, err = writeRate(ctx, tx, record, true, false); err != nil {
			return err
		}
		last, ok := latest[record.currency]
		if !ok || record.valid.After(last.valid) {
			latest[record.currency] = record
		}
		count++
	}
	for _, currency := range []string{"USD", "EUR"} {
		if record, ok := latest[currency]; ok {
			if _, err = writeRate(ctx, tx, record, false, false); err != nil {
				return err
			}
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	log.Printf("Imported %d historical rows and %d latest rates", count, len(latest))
	return nil
}
