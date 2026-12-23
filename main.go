package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata"

	"cloud.google.com/go/firestore"
	"github.com/joho/godotenv"
)

func main() {
	if err := run(); err != nil {
		slog.Error("Janus stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("could not load .env")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	demo := false
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "serve":
		case "demo":
			demo = true
		case "demo-stack":
			return runDemoStack(ctx, os.Args[2:])
		case "healthcheck":
			return healthcheck(ctx)
		case "approve-workbook":
			return approveWorkbook(ctx, os.Args[2:])
		case "setup-sheets-reader":
			return setupSheetsReader(ctx, os.Args[2:])
		case "generate-vapid-keys":
			return generateVAPIDKeys()
		case "--help", "-h", "help":
			fmt.Println("Usage: janus [serve|demo|demo-stack|approve-workbook|setup-sheets-reader|generate-vapid-keys|healthcheck]")
			return nil
		default:
			return fmt.Errorf("unknown command %q. Run janus --help", os.Args[1])
		}
	}
	return serve(ctx, demo)
}

func demoInProduction() bool {
	return env("JANUS_ENV", os.Getenv("FLASK_ENV")) == "production" || os.Getenv("K_SERVICE") != ""
}

func serve(ctx context.Context, demo bool) error {
	production := demoInProduction()
	if demo && production {
		return errors.New("the local demo is limited to development")
	}
	secret := os.Getenv("JWT_SECRET_KEY")
	if demo {
		var entropy [48]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return err
		}
		secret = base64.RawURLEncoding.EncodeToString(entropy[:])
	} else if secret == "" {
		if production {
			return errors.New("JWT_SECRET_KEY is required in production")
		}
		slog.Warn("using the local development JWT secret")
		secret = "dev-only-insecure-jwt-secret"
	}
	db := &database{}
	if demo || os.Getenv("JANUS_STORAGE") == "memory" {
		if production {
			return errors.New("memory storage is limited to local development")
		}
	} else {
		connectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		client, err := firestore.NewClient(connectCtx, env("GOOGLE_CLOUD_PROJECT", firestore.DetectProjectID))
		cancel()
		if err != nil {
			if production || os.Getenv("JANUS_STORAGE") == "firestore" {
				return errors.New("could not initialize Firestore: " + err.Error())
			}
			slog.Info("using in-memory storage")
		} else {
			defer client.Close()
			db.firestore = client
		}
	}
	cloud := &cloudServices{}
	defer cloud.close()
	app := &server{
		db: db, secret: []byte(secret), now: time.Now, cloud: cloud, demo: demo,
		http: &http.Client{Timeout: 120 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
	address := ":" + env("PORT", "5000")
	if demo {
		address = "127.0.0.1" + address
		if err := app.seedDemo(ctx); err != nil {
			return err
		}
		fmt.Printf("Local demo account %s / %s\n", demoEmail, demoPassword)
	}
	listener := &http.Server{
		Addr: address, Handler: app.routes(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second,
	}
	shutdown := make(chan error, 1)
	go func() {
		<-ctx.Done()
		deadline, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		shutdown <- listener.Shutdown(deadline)
	}()
	slog.Info("Janus listening", "address", address)
	if err := listener.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-shutdown
}

func healthcheck(ctx context.Context) error {
	client := &http.Client{Timeout: 2 * time.Second}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+env("PORT", "5000")+"/health", nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return fmt.Errorf("health endpoint returned %d", response.StatusCode)
	}
	return nil
}
