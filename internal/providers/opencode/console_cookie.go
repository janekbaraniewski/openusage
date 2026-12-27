package opencode

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"github.com/janekbaraniewski/openusage/internal/browsercookies"
)

const (
	ConsoleCookieDomain = "opencode.ai"
	ConsoleCookieName   = "__Host-console_session"
)

// ReadConsoleCookie accepts the current host-only cookie and the legacy cookie
// for installations that still use the old console session format.
func ReadConsoleCookie(ctx context.Context, reader browsercookies.Reader, browser string) (browsercookies.Cookie, error) {
	cookie, err := reader.ReadCookie(ctx, ConsoleCookieDomain, ConsoleCookieName, browser)
	if err == nil && cookie.Value != "" && !cookie.IsExpired() {
		return cookie, nil
	}
	if err != nil && !errors.Is(err, browsercookies.ErrNoCookieFound) {
		return browsercookies.Cookie{}, err
	}

	cookie, err = reader.ReadCookie(ctx, ConsoleCookieDomain, "auth", browser)
	if err == nil && cookie.Value != "" && !cookie.IsExpired() {
		return cookie, nil
	}
	if err != nil && !errors.Is(err, browsercookies.ErrNoCookieFound) {
		return browsercookies.Cookie{}, err
	}
	if runtime.GOOS == "windows" && browsercookies.IsKeychainProtected(browser) {
		return browsercookies.Cookie{}, fmt.Errorf("no readable OpenCode cookie in %s. Windows Chromium may protect the session with app-bound encryption. Sign in to OpenCode in Firefox and select it here", browser)
	}
	return browsercookies.Cookie{}, browsercookies.ErrNoCookieFound
}
