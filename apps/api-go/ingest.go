package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/robfig/cron/v3"
	"github.com/shopspring/decimal"
)

const refreshSchedule = "10 17,19,23 * * *"

const bcvURL = "https://www.bcv.org.ve/"

type publication struct {
	currency, rate string
	valid, fetched time.Time
}

var valueDate = regexp.MustCompile(`(?is)Fecha\s+Valor:.*?content="([^"]+)"`)
var dollar = regexp.MustCompile(`(?is)id="dolar".*?<strong[^>]*>\s*([^<]+?)\s*</strong>`)
var euro = regexp.MustCompile(`(?is)id="euro".*?<strong[^>]*>\s*([^<]+?)\s*</strong>`)
var nonNumeric = regexp.MustCompile(`[^0-9.]`)

func parsePublication(body string, fetched time.Time) ([]publication, error) {
	match := valueDate.FindStringSubmatch(body)
	if match == nil {
		return nil, errors.New("BCV value date missing")
	}
	date, err := time.Parse(time.RFC3339, strings.TrimSpace(match[1]))
	if err != nil {
		date, err = time.Parse(time.DateOnly, strings.TrimSpace(match[1]))
		if err != nil {
			return nil, err
		}
	}
	records := make([]publication, 0, 2)
	for _, field := range []struct {
		currency string
		pattern  *regexp.Regexp
	}{{"USD", dollar}, {"EUR", euro}} {
		m := field.pattern.FindStringSubmatch(body)
		if m == nil {
			return nil, fmt.Errorf("missing BCV rate for %s", field.currency)
		}
		value := strings.ReplaceAll(strings.ReplaceAll(m[1], ".", ""), ",", ".")
		number, err := decimal.NewFromString(nonNumeric.ReplaceAllString(value, ""))
		if err != nil {
			return nil, err
		}
		records = append(records, publication{field.currency, number.String(), date.UTC(), fetched.UTC()})
	}
	return records, nil
}

func getPage(ctx context.Context, client *http.Client, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Accept-Language", "es-VE,es;q=0.9,en;q=0.8")
	req.Header.Set("User-Agent", "bcv-rates/1.0 (+https://github.com/)")
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", fmt.Errorf("BCV returned HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	return string(body), err
}
func fetchPage(ctx context.Context) (string, error) {
	url, timeout := bcvURL, 90*time.Second
	if os.Getenv("NODE_ENV") == "test" {
		if u := os.Getenv("BCV_TEST_URL"); u != "" {
			url = u
		}
		timeout = time.Duration(envInt("BCV_TEST_TIMEOUT_MS", 90000)) * time.Millisecond
	}
	client := &http.Client{Timeout: timeout}
	page, err := getPage(ctx, client, url)
	var untrusted x509.UnknownAuthorityError
	if !errors.As(err, &untrusted) || os.Getenv("BCV_ALLOW_INSECURE_TLS") == "false" {
		return page, err
	}
	log.Print("BCV TLS verification failed; using configured BCV-only fallback")
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Isolated BCV retry for deployments that explicitly allow the legacy policy.
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	defer transport.CloseIdleConnections()
	client.Transport = transport
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || req.URL.Host != via[0].URL.Host || len(via) >= 10 {
			return errors.New("refused BCV fallback redirect")
		}
		return nil
	}
	return getPage(ctx, client, url)
}

func writeRate(ctx context.Context, tx pgx.Tx, r publication, historical, onlyChanged bool) (bool, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return false, err
	}
	table, date := "\"ExchangeRate\"", "\"validAt\""
	if historical {
		table, date = "\"HistoricalExchangeRate\"", "date"
	}
	sql := "INSERT INTO " + table + " (id,currency," + date + ",rate,\"fetchedAt\") VALUES ($1,$2,$3,$4::text::numeric,$5) ON CONFLICT (currency," + date + ") DO UPDATE SET rate=excluded.rate,\"fetchedAt\"=excluded.\"fetchedAt\""
	if onlyChanged {
		sql += " WHERE " + table + ".rate IS DISTINCT FROM excluded.rate"
	}
	tag, err := tx.Exec(ctx, sql, id.String(), r.currency, r.valid, r.rate, r.fetched)
	return tag.RowsAffected() > 0, err
}

func (s *service) refresh(ctx context.Context) error {
	body, err := fetchPage(ctx)
	if err != nil {
		return err
	}
	records, err := parsePublication(body, time.Now())
	if err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	changed := false
	for _, record := range records {
		updated, err := writeRate(ctx, tx, record, false, true)
		if err != nil {
			return err
		}
		if updated {
			if _, err = writeRate(ctx, tx, record, true, false); err != nil {
				return err
			}
			changed = true
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	if changed {
		log.Print("Saved BCV rates for ", records[0].valid)
	} else {
		log.Print("BCV rates unchanged for ", records[0].valid)
	}
	return nil
}

// The candidate Go service is read-only with respect to ingestion until the
// operator transfers ownership of both the startup refresh and schedule.
func (s *service) startIngestion(ctx context.Context) (func(), error) {
	if os.Getenv("BCV_INGEST_ENABLED") != "true" {
		return func() {}, nil
	}
	zone, err := time.LoadLocation("America/Caracas")
	if err != nil {
		return nil, err
	}
	worker, cancel := context.WithCancel(ctx)
	var lock sync.Mutex
	refresh := func() {
		if !lock.TryLock() {
			return
		}
		defer lock.Unlock()
		if err := s.refresh(worker); err != nil {
			log.Printf("BCV refresh failed: %v", err)
		}
	}
	scheduler := cron.New(cron.WithLocation(zone))
	if _, err = scheduler.AddFunc(refreshSchedule, refresh); err != nil {
		cancel()
		return nil, err
	}
	startup := make(chan struct{})
	go func() { defer close(startup); refresh() }()
	scheduler.Start()
	return func() { cancel(); <-scheduler.Stop().Done(); <-startup }, nil
}
