package scraper

import (
	"errors"

	"idolhub/internal/download"
)

// ErrAuthExpired means the platform rejected the session. It pauses the session, so never use it for other failures.
var ErrAuthExpired = errors.New("authentication token expired or invalid")

// ErrNoSession means there are no usable cookies on this side. The platform rejected nothing, so it does not pause the session.
var ErrNoSession = errors.New("no saved session")

// ErrRateLimited means the platform throttles requests: the session is valid, so retry later and keep the cookies.
var ErrRateLimited = download.ErrRateLimited
