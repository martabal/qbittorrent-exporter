package qbit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	API "qbit-exp/api"
	app "qbit-exp/app"
	"qbit-exp/logger"
)

// authMu serializes login attempts. apiRequest can be reached from several
// goroutines within a single scrape (static data + tracker workers), and an
// unguarded concurrent login would race on the stored cookie and could flood
// qBittorrent with login requests until it bans the exporter's IP.
var authMu sync.Mutex

func Auth() error {
	authMu.Lock()
	defer authMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), app.QBittorrent.Timeout)
	defer cancel()

	params := url.Values{
		"username": {app.QBittorrent.LegacyAuth.Username},
		"password": {app.QBittorrent.LegacyAuth.Password},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, app.QBittorrent.BaseUrl+"/api/v2/auth/login", strings.NewReader(params.Encode()))
	if err != nil {
		err := fmt.Errorf("%s %w", API.ErrorWithUrl, err)
		logger.Error(err.Error())

		return err
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	if app.QBittorrent.BasicAuth != nil {
		req.SetBasicAuth(app.QBittorrent.BasicAuth.Username, app.QBittorrent.BasicAuth.Password)
	}

	resp, err := app.HttpClient.Do(req)

	// Check the error first: ctx.Err() can already be DeadlineExceeded by the
	// time the context expires, even when the response completed successfully
	// (and races the deadline) — that response should not be discarded.
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			logger.Error(API.QbittorrentTimeOut)

			return context.DeadlineExceeded
		}

		err := fmt.Errorf("%s: %w", API.ErrorConnect, err)
		logger.Error(err.Error())

		return err
	}

	defer func() {
		// Drain the remainder of the body so the connection can be reused
		// instead of being closed by the transport.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))

		err := resp.Body.Close()
		if err != nil {
			logger.Error(fmt.Sprintf("Error closing body %v", err))
		}
	}()

	if resp.StatusCode == http.StatusOK {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			err := fmt.Errorf("error reading the body: %w", err)
			logger.Error(err.Error())

			return err
		}

		if string(body) == "Fails." {
			err := errors.New("authentication error, check your qBittorrent username / password")
			logger.Error(err.Error())

			return err
		}
	} else if resp.StatusCode != http.StatusNoContent {
		err := fmt.Errorf("authentication failed, status code: %d", resp.StatusCode)
		if resp.StatusCode == http.StatusForbidden && app.QBittorrent.LegacyAuth.Cookie.Value == nil {
			err = fmt.Errorf("%w. qBittorrent has probably banned your IP", err)
		}

		logger.Error(err.Error())

		return err
	}

	cookieValue, ok := parseAuthCookie(resp.Header)
	if !ok {
		err := errors.New("authentication response did not contain a Set-Cookie header")
		logger.Error(err.Error())

		return err
	}

	app.QBittorrent.LegacyAuth.Cookie.Value = &cookieValue

	logger.Info("New cookie for auth stored")

	return nil
}

// parseAuthCookie extracts the value of the first usable cookie from the
// Set-Cookie headers of the login response (e.g. "SID=abc123; Path=/").
func parseAuthCookie(header http.Header) (string, bool) {
	for _, cookie := range header.Values("Set-Cookie") {
		pair, _, _ := strings.Cut(cookie, ";")
		if _, value, found := strings.Cut(pair, "="); found && value != "" {
			return value, true
		}
	}

	return "", false
}
