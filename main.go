package main

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	app "qbit-exp/app"
	logger "qbit-exp/logger"
	"qbit-exp/qbit"

	vmmetrics "github.com/VictoriaMetrics/metrics"
)

func init() {
	vmmetrics.ExposeMetadata(true)
}

func main() {
	app.LoadEnv()

	if app.QBittorrent.APIKey == nil {
		err := qbit.Auth()
		if err != nil {
			logger.Error("Initial authentication failed: " + err.Error())
			os.Exit(1)
		}
	}

	metrics := func(w http.ResponseWriter, req *http.Request) {
		metrics(w, req, qbit.AllRequests)
	}
	if app.Exporter.BasicAuth != nil {
		metrics = basicAuth(metrics)
	}

	http.HandleFunc(app.Exporter.Path, metrics)

	http.HandleFunc("/healthz", healthz)

	http.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, app.Exporter.Path, http.StatusFound)
	})

	addr := fmt.Sprintf("%s:%d", app.Exporter.Host, app.Exporter.Port)

	logger.Info("Starting the exporter")

	server := &http.Server{ //nolint:exhaustruct_v5
		Addr:              addr,
		ReadHeaderTimeout: 3 * time.Second,
	}

	// Shut down gracefully on SIGINT/SIGTERM instead of killing in-flight
	// scrapes abruptly.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		err := server.Shutdown(shutdownCtx)
		if err != nil {
			logger.Error("Error during shutdown: " + err.Error())
		}
	}()

	err := server.ListenAndServe()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		panic(err)
	}
}

func metrics(w http.ResponseWriter, req *http.Request, allRequestsFunc func(*vmmetrics.Set) error) {
	ip, _, err := net.SplitHostPort(req.RemoteAddr)

	logMsg := "New request"
	if err == nil {
		logMsg = fmt.Sprintf("%s from %s", logMsg, ip)
	}

	logger.Trace(logMsg)

	metricsSet := vmmetrics.NewSet()

	err = allRequestsFunc(metricsSet)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	} else {
		metricsSet.WritePrometheus(w)
	}
}

// healthz reports server liveness without triggering a metrics collection.
func healthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

func basicAuth(h http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		if ok {
			// Constant-time comparison to avoid leaking credentials through
			// response timing.
			if hmac.Equal([]byte(username), []byte(app.Exporter.BasicAuth.Username)) &&
				hmac.Equal([]byte(password), []byte(app.Exporter.BasicAuth.Password)) {
				h.ServeHTTP(w, r)

				return
			}
		}

		logErr := "Invalid auth"

		ip, _, err := net.SplitHostPort(r.RemoteAddr)
		if err == nil {
			logErr = fmt.Sprintf("%s from %s", logErr, ip)
		}

		logger.Warn(logErr)

		w.Header().Set("WWW-Authenticate", `Basic realm="restricted", charset="UTF-8"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
	})
}
