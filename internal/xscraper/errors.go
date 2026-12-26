package xscraper

import (
	"fmt"
	"slices"
	"strings"
)

type gqlError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// gqlErrors is the "errors" list X puts next to or instead of "data".
type gqlErrors []gqlError

const codeRateLimited = 88

// sessionCodes mean the session itself is rejected: 32 not authenticated, 64 own account suspended, 89 bad token,
// 215 bad authentication data, 239 bad guest token, 326 own account locked, 353 csrf mismatch.
var sessionCodes = []int{32, 64, 89, 215, 239, 326, 353}

// userMissingCodes are about the requested user: 50 not found, 63 suspended.
var userMissingCodes = []int{50, 63}

// sessionErr returns a RateLimitError or ErrAuthExpired when an error concerns the whole session, else nil.
func (es gqlErrors) sessionErr() error {
	for _, e := range es {
		if e.Code == codeRateLimited {
			return &RateLimitError{}
		}
		if slices.Contains(sessionCodes, e.Code) {
			return fmt.Errorf("%w: graphql code %d: %s", ErrAuthExpired, e.Code, truncate(e.Message))
		}
	}
	return nil
}

func (es gqlErrors) userMissing() bool {
	return slices.ContainsFunc(es, func(e gqlError) bool { return slices.Contains(userMissingCodes, e.Code) })
}

// err turns the list into one error, or nil when it is empty.
func (es gqlErrors) err() error {
	if len(es) == 0 {
		return nil
	}
	if err := es.sessionErr(); err != nil {
		return err
	}
	msgs := make([]string, 0, len(es))
	for _, e := range es {
		msgs = append(msgs, fmt.Sprintf("code %d: %s", e.Code, e.Message))
	}
	return fmt.Errorf("graphql errors: %s", truncate(strings.Join(msgs, "; ")))
}
