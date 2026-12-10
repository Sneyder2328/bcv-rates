package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/auth"
	"google.golang.org/api/option"
)

type authentication struct {
	mu     sync.Mutex
	client *auth.Client
}
type serviceAccount struct {
	ProjectID   string
	ClientEmail string
	PrivateKey  string
}

func (a *authentication) firebaseClient(ctx context.Context) (*auth.Client, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.client != nil {
		return a.client, nil
	}
	project := os.Getenv("FIREBASE_PROJECT_ID")
	var account serviceAccount
	if err := json.Unmarshal([]byte(os.Getenv("FIREBASE_SERVICE_ACCOUNT_JSON")), &account); err != nil || account.ProjectID == "" || account.ClientEmail == "" || account.PrivateKey == "" {
		account = serviceAccount{project, os.Getenv("FIREBASE_CLIENT_EMAIL"), strings.ReplaceAll(os.Getenv("FIREBASE_PRIVATE_KEY"), `\n`, "\n")}
	}
	var opts []option.ClientOption
	if account.ProjectID != "" && account.ClientEmail != "" && account.PrivateKey != "" {
		project = account.ProjectID
		credentials, _ := json.Marshal(map[string]string{"type": "service_account", "project_id": project, "client_email": account.ClientEmail, "private_key": account.PrivateKey, "token_uri": "https://oauth2.googleapis.com/token"})
		opts = append(opts, option.WithCredentialsJSON(credentials))
	}
	var cfg *firebase.Config
	if project != "" {
		cfg = &firebase.Config{ProjectID: project}
	}
	app, err := firebase.NewApp(ctx, cfg, opts...)
	if err != nil {
		return nil, err
	}
	a.client, err = app.Auth(ctx)
	return a.client, err
}

func (s *service) identify(r *http.Request) identity {
	header := strings.TrimSpace(os.Getenv("INTERNAL_API_KEY_HEADER"))
	if header == "" {
		header = "x-internal-api-key"
	}
	key := strings.TrimSpace(os.Getenv("INTERNAL_API_KEY"))
	user := identity{trusted: key != "" && subtle.ConstantTimeCompare([]byte(key), []byte(strings.TrimSpace(r.Header.Get(header)))) == 1}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		return user
	}
	client, err := s.auth.firebaseClient(r.Context())
	if err != nil {
		log.Print("Firebase Admin initialization failed")
		return user
	}
	decoded, err := client.VerifyIDToken(r.Context(), strings.TrimSpace(token))
	if err == nil {
		user.uid = decoded.UID
	}
	return user
}
