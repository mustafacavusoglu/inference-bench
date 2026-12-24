package main

// Rules for the addresses in a config: what may be stored in a run file, and which address gets the
// endpoint's credentials.

import (
	"cmp"
	"fmt"
	"net/url"
	"strings"
)

// checkStoredURL refuses an address that would put a secret into the run file and the report
// (user:password@ or ?token=). An address that cannot be parsed is refused too: it cannot be checked.
// The error never repeats the address. hint says where the secret belongs.
func checkStoredURL(field, raw, hint string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("%s geçersiz: http:// veya https:// ile başlayan bir adres olmalı", field)
	}
	if u.User != nil || u.RawQuery != "" {
		return fmt.Errorf("%s içinde kullanıcı:parola veya sorgu (?token=...) olmasın: run dosyasına ve rapora yazılır. %s", field, hint)
	}
	return nil
}

func (c Config) checkURLs() error {
	const auth = "api_key veya headers kullanın"
	return cmp.Or(
		checkStoredURL("endpoint.url", c.Endpoint.URL, auth),
		checkStoredURL("endpoint.metrics_url", c.Endpoint.MetricsURL, auth),
		checkStoredURL("prometheus.url", c.Prometheus.URL, "Token için IBENCH_PROM_TOKEN ortam değişkenini kullanın (yalnız ibench run)"),
	)
}

// scrubURLs removes what checkURLs refuses from a run that was not checked: an imported file, or one that an
// older version stored.
func scrubURLs(r *Run) {
	c := &r.Config
	ps := []*string{&c.Endpoint.URL, &c.Endpoint.MetricsURL, &c.Prometheus.URL}
	if r.Resolved != nil {
		ps = append(ps, &r.Resolved.BaseURL)
		if r.Resolved.MetricsURL != nil {
			ps = append(ps, r.Resolved.MetricsURL)
		}
	}
	for _, p := range ps {
		u, err := url.Parse(strings.TrimSpace(*p))
		switch {
		case err != nil || u.Opaque != "":
			*p = ""
		case u.User != nil || u.RawQuery != "":
			u.User, u.RawQuery = nil, ""
			*p = u.String()
		}
	}
}

// metricsAuth: the endpoint's key and headers go to metrics_url only when it is the same server as the endpoint
// (scheme, host and port). The metrics of a gateway's backend, or an address in somebody else's config, get none.
func metricsAuth(root, metrics string, a reqAuth) reqAuth {
	if o := origin(root); o == "" || o != origin(metrics) {
		return reqAuth{}
	}
	return a
}

// origin is scheme://host:port in lower case with the default port filled in; "" when raw is not http(s).
func origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return ""
	case port == "" && u.Scheme == "http":
		port = "80"
	case port == "":
		port = "443"
	}
	return u.Scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
}
