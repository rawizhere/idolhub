package cookies

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

// ParseNetscape parses a Netscape HTTP Cookie File (the format produced by the Cookie-Editor browser extension) into
// fhttp cookies. Lines look like:  #HttpOnly_.instagram.com\tTRUE\t/\tTRUE\t1801259143\tig_did\t9C49...
// Only cookies for domainSuffix or its subdomains are returned; everything else is ignored.
func ParseNetscape(raw, domainSuffix string) ([]*fhttp.Cookie, error) {
	domainSuffix = strings.TrimPrefix(strings.ToLower(domainSuffix), ".")
	var cookies []*fhttp.Cookie
	for i, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || line == `""` {
			continue
		}
		httpOnly := false
		if strings.HasPrefix(line, "#HttpOnly_") {
			httpOnly = true
			line = strings.TrimPrefix(line, "#HttpOnly_")
		} else if strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "\t", 8)
		if len(parts) < 7 {
			return nil, fmt.Errorf("line %d is not a netscape cookie line", i+1)
		}
		domain := parts[0]
		path := parts[2]
		secure := parts[3]
		expires := parts[4]
		name := parts[5]
		value := strings.Join(parts[6:], "\t")
		// Cookie-Editor writes empty values as a literal "" pair.
		if value == `""` {
			value = ""
		}
		host := strings.TrimPrefix(strings.ToLower(domain), ".")
		if domainSuffix != "" && host != domainSuffix && !strings.HasSuffix(host, "."+domainSuffix) {
			continue
		}
		exp, err := strconv.ParseInt(expires, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("line %d has a bad cookie expiry", i+1)
		}
		var expiry time.Time
		if exp != 0 {
			expiry = time.Unix(exp, 0)
		}
		cookies = append(cookies, &fhttp.Cookie{
			Name:     name,
			Value:    value,
			Domain:   domain,
			Path:     path,
			Secure:   secure == "TRUE",
			HttpOnly: httpOnly,
			Expires:  expiry,
		})
	}
	if len(cookies) == 0 {
		return nil, fmt.Errorf("no %s cookies found in the netscape file", domainSuffix)
	}
	return cookies, nil
}

type jsonCookie struct {
	Domain         string  `json:"domain"`
	ExpirationDate float64 `json:"expirationDate"`
	HostOnly       bool    `json:"hostOnly"`
	HTTPOnly       bool    `json:"httpOnly"`
	Name           string  `json:"name"`
	Path           string  `json:"path"`
	Secure         bool    `json:"secure"`
	Value          string  `json:"value"`
}

// JSONToNetscape converts a Cookie-Editor JSON export (an array of cookie objects) to the Netscape format ParseNetscape reads.
func JSONToNetscape(raw string) (string, error) {
	var in []jsonCookie
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return "", fmt.Errorf("cookie JSON export: %w", err)
	}
	if len(in) == 0 {
		return "", fmt.Errorf("cookie JSON export is empty")
	}
	var b strings.Builder
	b.WriteString("# Netscape HTTP Cookie File\n")
	for _, c := range in {
		if c.Name == "" || c.Domain == "" {
			continue
		}
		if c.HTTPOnly {
			b.WriteString("#HttpOnly_")
		}
		path := c.Path
		if path == "" {
			path = "/"
		}
		value := c.Value
		if value == "" {
			value = `""`
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
			c.Domain, boolFlag(!c.HostOnly), path, boolFlag(c.Secure), int64(c.ExpirationDate), c.Name, value)
	}
	return b.String(), nil
}

func boolFlag(v bool) string {
	if v {
		return "TRUE"
	}
	return "FALSE"
}
