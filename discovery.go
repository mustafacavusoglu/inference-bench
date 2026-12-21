package main

// Model discovery for the UI picker: KServe InferenceServices, and Services / Routes that look like
// model servers, read from the Kubernetes API with the ServiceAccount token (in-cluster only).

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

// modelHint matches names, labels, annotations and port names of typical model servers.
var modelHint = regexp.MustCompile(`(?i)vllm|predictor|openai|kserve|llm|model|serving`)

type kubeMeta struct {
	Name        string            `json:"name"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
}

// hinted: does any name, label or annotation key/value look like a model server?
func (m kubeMeta) hinted(extra ...string) bool {
	parts := append([]string{m.Name}, extra...)
	for k, v := range m.Labels {
		parts = append(parts, k, v)
	}
	for k := range m.Annotations {
		parts = append(parts, k)
	}
	return slices.ContainsFunc(parts, modelHint.MatchString)
}

// Candidate is one endpoint the UI can put into the form.
type Candidate struct {
	Kind      string   `json:"kind"` // InferenceService | Service | Route
	Name      string   `json:"name"`
	Namespace string   `json:"namespace"`
	URL       string   `json:"url,omitempty"`
	Ready     *bool    `json:"ready,omitempty"`
	Detail    string   `json:"detail,omitempty"`
	Endpoint  Endpoint `json:"endpoint"`
}

type Discovery struct {
	Namespaces []string    `json:"namespaces"`
	Items      []Candidate `json:"items"`
	Warnings   []string    `json:"warnings"`
}

// discover lists candidates in the namespaces. A missing CRD (KServe not installed) is skipped;
// other errors (no permission) become warnings, so one denied kind does not hide the others.
func discover(ctx context.Context, namespaces []string) Discovery {
	d := Discovery{Namespaces: namespaces, Items: []Candidate{}, Warnings: []string{}}
	warn := func(err error) {
		if !strings.HasPrefix(err.Error(), "bulunamadı") {
			d.Warnings = append(d.Warnings, err.Error())
		}
	}
	for _, ns := range namespaces {
		var isvcs struct {
			Items []struct {
				Metadata kubeMeta `json:"metadata"`
				Status   struct {
					URL     string `json:"url"`
					Address struct {
						URL string `json:"url"`
					} `json:"address"`
					Conditions []struct {
						Type   string `json:"type"`
						Status string `json:"status"`
					} `json:"conditions"`
				} `json:"status"`
			} `json:"items"`
		}
		if err := kubeGet(ctx, "/apis/serving.kserve.io/v1beta1/namespaces/"+ns+"/inferenceservices", &isvcs); err != nil {
			warn(err)
		}
		for _, it := range isvcs.Items {
			ready := false
			for _, c := range it.Status.Conditions {
				if c.Type == "Ready" {
					ready = c.Status == "True"
				}
			}
			// the cluster-internal address skips the Route and the gateway; the external URL is the fallback
			u := cmp.Or(it.Status.Address.URL, it.Status.URL)
			c := Candidate{Kind: "InferenceService", Name: it.Metadata.Name, Namespace: ns, URL: u, Ready: &ready,
				Endpoint: Endpoint{Type: "url", URL: u, Port: 8080, Scheme: "http", VerifyTLS: true}}
			if u == "" { // not ready yet: KServe names the predictor Service <isvc>-predictor
				c.Endpoint = Endpoint{Type: "service", Name: it.Metadata.Name + "-predictor", Namespace: ns, Port: 80, Scheme: "http", VerifyTLS: true}
			}
			d.Items = append(d.Items, c)
		}

		var svcs struct {
			Items []struct {
				Metadata kubeMeta `json:"metadata"`
				Spec     struct {
					Ports []struct {
						Name string `json:"name"`
						Port int    `json:"port"`
					} `json:"ports"`
				} `json:"spec"`
			} `json:"items"`
		}
		if err := kubeGet(ctx, "/api/v1/namespaces/"+ns+"/services", &svcs); err != nil {
			warn(err)
		}
		for _, it := range svcs.Items {
			var names []string
			for _, p := range it.Spec.Ports {
				names = append(names, p.Name)
			}
			if len(it.Spec.Ports) == 0 || !it.Metadata.hinted(names...) {
				continue
			}
			p := it.Spec.Ports[0]
			for _, q := range it.Spec.Ports {
				if modelHint.MatchString(q.Name) || q.Name == "http" || q.Port == 8000 || q.Port == 8080 {
					p = q
					break
				}
			}
			scheme := "http"
			if p.Port == 443 || p.Port == 8443 || strings.Contains(p.Name, "https") {
				scheme = "https"
			}
			d.Items = append(d.Items, Candidate{Kind: "Service", Name: it.Metadata.Name, Namespace: ns,
				Detail:   fmt.Sprintf("port %d %s", p.Port, p.Name),
				Endpoint: Endpoint{Type: "service", Name: it.Metadata.Name, Namespace: ns, Port: p.Port, Scheme: scheme, VerifyTLS: true}})
		}

		var routes struct {
			Items []struct {
				Metadata kubeMeta `json:"metadata"`
				Spec     struct {
					Host string `json:"host"`
					To   struct {
						Name string `json:"name"`
					} `json:"to"`
					TLS *struct{} `json:"tls"`
				} `json:"spec"`
			} `json:"items"`
		}
		if err := kubeGet(ctx, "/apis/route.openshift.io/v1/namespaces/"+ns+"/routes", &routes); err != nil {
			warn(err)
		}
		for _, it := range routes.Items {
			if !it.Metadata.hinted(it.Spec.To.Name) {
				continue
			}
			scheme := "http"
			if it.Spec.TLS != nil {
				scheme = "https"
			}
			d.Items = append(d.Items, Candidate{Kind: "Route", Name: it.Metadata.Name, Namespace: ns, URL: scheme + "://" + it.Spec.Host,
				Detail:   "→ " + it.Spec.To.Name,
				Endpoint: Endpoint{Type: "route", Name: it.Metadata.Name, Namespace: ns, Port: 8080, Scheme: "http", VerifyTLS: true}})
		}
	}
	return d
}

// discoverNamespaces: the asked namespace (validated, and in IBENCH_NAMESPACES when that is set),
// or every allowed namespace when none is asked.
func discoverNamespaces(ns string) ([]string, int, error) {
	allowed := envList("IBENCH_NAMESPACES")
	if ns == "" {
		if len(allowed) == 0 {
			return nil, 400, errors.New("namespace gerekli: /api/discover?namespace=<ad>")
		}
		return allowed, 0, nil
	}
	if !dnsName.MatchString(ns) || len(ns) > 63 {
		return nil, 400, fmt.Errorf("geçersiz namespace: %q", ns)
	}
	if err := checkNamespace(Endpoint{Type: "service", Namespace: ns}); err != nil {
		return nil, 403, err
	}
	return []string{ns}, 0, nil
}

func (s *server) discover(w http.ResponseWriter, r *http.Request) {
	nss, code, err := discoverNamespaces(strings.TrimSpace(r.URL.Query().Get("namespace")))
	if err != nil {
		fail(w, code, err.Error())
		return
	}
	if saToken() == "" {
		fail(w, 400, "küme dışında çalışıyor: kümeden model listesi yalnız OpenShift pod'unda (ServiceAccount token ile) alınabilir, endpoint'i elle girin")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	reply(w, discover(ctx, nss))
}
