package main

// Sweep runtime "openshift": instead of starting a container, patch the args of the vLLM container of an
// existing InferenceService or Deployment for each variant, wait for the rollout, benchmark the endpoint
// of the bench block, and put the original args back at the end (also after a failure or Ctrl-C).
// Needs patch permission on that one resource: openshift/rbac-sweep.yaml.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// restorer is a runtime that changes a long-lived resource and must undo it when the sweep ends.
type restorer interface {
	Restore(ctx context.Context) error
}

func (s SweepServer) validateOpenShift() error {
	switch {
	case s.Kind != "InferenceService" && s.Kind != "Deployment":
		return errors.New("server.kind: InferenceService | Deployment")
	case !dnsName.MatchString(s.Name) || !dnsName.MatchString(s.Namespace):
		return fmt.Errorf("server.name / server.namespace geçersiz: %q / %q", s.Name, s.Namespace)
	case s.Container != "" && !dnsName.MatchString(s.Container):
		return fmt.Errorf("server.container geçersiz: %q", s.Container)
	case s.ReadyTimeoutS <= 0 || s.ReadyTimeoutS > 7200:
		return errors.New("server.ready_timeout_s (0,7200] olmalı")
	}
	return nil
}

type kubeContainer struct {
	Name string   `json:"name"`
	Args []string `json:"args"`
}

type openshiftRuntime struct {
	s        SweepServer
	path     string   // API path of the resource
	argsPath string   // JSON pointer of the container args
	namePath string   // JSON pointer of the container name, checked by a "test" op ("" = no name)
	Orig     []string // args before the sweep
	hadArgs  bool
	patched  bool
	gen      int64 // metadata.generation after the latest patch
}

// newOpenShiftRuntime reads the resource once and remembers the original args of the vLLM container.
func newOpenShiftRuntime(ctx context.Context, s SweepServer) (*openshiftRuntime, error) {
	rt := &openshiftRuntime{s: s}
	var obj struct {
		Metadata struct {
			Generation int64 `json:"generation"`
		} `json:"metadata"`
		Spec struct {
			Template struct {
				Spec struct {
					Containers []kubeContainer `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
			Predictor struct {
				Containers []kubeContainer `json:"containers"`
				Model      *struct {
					Args *[]string `json:"args"`
				} `json:"model"`
			} `json:"predictor"`
		} `json:"spec"`
	}
	var cs []kubeContainer
	var base, def string
	if s.Kind == "Deployment" {
		rt.path = fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments/%s", s.Namespace, s.Name)
		base = "/spec/template/spec/containers/"
	} else {
		rt.path = fmt.Sprintf("/apis/serving.kserve.io/v1beta1/namespaces/%s/inferenceservices/%s", s.Namespace, s.Name)
		base, def = "/spec/predictor/containers/", "kserve-container"
	}
	if err := kubeGet(ctx, rt.path, &obj); err != nil {
		return nil, err
	}
	rt.gen = obj.Metadata.Generation
	if s.Kind == "Deployment" {
		cs = obj.Spec.Template.Spec.Containers
	} else {
		cs = obj.Spec.Predictor.Containers
	}
	if s.Kind == "InferenceService" && len(cs) == 0 { // the usual case: a ServingRuntime + spec.predictor.model
		if obj.Spec.Predictor.Model == nil {
			return nil, errors.New("InferenceService'te spec.predictor.model veya spec.predictor.containers yok")
		}
		rt.argsPath = "/spec/predictor/model/args"
		if a := obj.Spec.Predictor.Model.Args; a != nil {
			rt.Orig, rt.hadArgs = *a, true
		}
		return rt, nil
	}
	want := cmp.Or(s.Container, def)
	var names []string
	for i, c := range cs {
		names = append(names, c.Name)
		if c.Name == want || (want == "" && len(cs) == 1) {
			rt.argsPath, rt.namePath = fmt.Sprintf("%s%d/args", base, i), fmt.Sprintf("%s%d/name", base, i)
			rt.Orig, rt.hadArgs, rt.s.Container = c.Args, c.Args != nil, c.Name
		}
	}
	if rt.argsPath == "" {
		return nil, fmt.Errorf("konteyner bulunamadı: server.container = %q (konteynerler: %s)", s.Container, strings.Join(names, ", "))
	}
	return rt, nil
}

// patch writes args (nil = remove the field) with a JSON patch; the "test" op makes the patch fail
// instead of changing another container when the container list changed since the start.
func (rt *openshiftRuntime) patch(ctx context.Context, args []string) error {
	var ops []map[string]any
	if rt.namePath != "" {
		ops = append(ops, map[string]any{"op": "test", "path": rt.namePath, "value": rt.s.Container})
	}
	if args == nil {
		ops = append(ops, map[string]any{"op": "remove", "path": rt.argsPath})
	} else {
		ops = append(ops, map[string]any{"op": "add", "path": rt.argsPath, "value": args})
	}
	body, _ := json.Marshal(ops)
	var res struct {
		Metadata struct {
			Generation int64 `json:"generation"`
		} `json:"metadata"`
	}
	if err := kubeDo(ctx, "PATCH", rt.path, "application/json-patch+json", body, &res); err != nil {
		return fmt.Errorf("%s/%s güncellenemedi: %w", rt.s.Kind, rt.s.Name, err)
	}
	rt.gen = res.Metadata.Generation
	return nil
}

// Start patches the variant's args over the original args and waits until the rollout is complete.
func (rt *openshiftRuntime) Start(ctx context.Context, s SweepServer, v SweepVariant) error {
	prev := rt.gen
	rt.patched = true // before the PATCH: if it was applied but the answer got lost, Restore must still run (it is idempotent)
	if err := rt.patch(ctx, mergeFlags(rt.Orig, mergeVariant(s.BaseArgs, v))); err != nil {
		return err
	}
	return rt.waitRollout(ctx, prev)
}

// mergeVariant puts base_args under the variant: the deployed args get base_args, then the variant wins.
func mergeVariant(baseArgs []string, v SweepVariant) SweepVariant {
	return SweepVariant{Name: v.Name, Args: mergeFlags(baseArgs, v), Unset: v.Unset}
}

func (rt *openshiftRuntime) waitRollout(ctx context.Context, prevGen int64) error {
	deadline := time.Now().Add(time.Duration(rt.s.ReadyTimeoutS * float64(time.Second)))
	sawNotReady, last := false, ""
	for {
		var obj struct {
			Spec struct {
				Replicas *int `json:"replicas"`
			} `json:"spec"`
			Status struct {
				ObservedGeneration int64 `json:"observedGeneration"`
				Replicas           int   `json:"replicas"`
				UpdatedReplicas    int   `json:"updatedReplicas"`
				AvailableReplicas  int   `json:"availableReplicas"`
				Conditions         []struct {
					Type    string `json:"type"`
					Status  string `json:"status"`
					Reason  string `json:"reason"`
					Message string `json:"message"`
				} `json:"conditions"`
			} `json:"status"`
		}
		err := kubeGet(ctx, rt.path, &obj)
		if err == nil {
			st := obj.Status
			if rt.s.Kind == "Deployment" {
				want := 1
				if obj.Spec.Replicas != nil {
					want = *obj.Spec.Replicas
				}
				for _, c := range st.Conditions {
					if c.Type == "Progressing" && c.Reason == "ProgressDeadlineExceeded" {
						return fmt.Errorf("rollout ilerlemiyor: %s", c.Message)
					}
				}
				last = fmt.Sprintf("güncel %d / hazır %d / toplam %d, istenen %d", st.UpdatedReplicas, st.AvailableReplicas, st.Replicas, want)
				if st.ObservedGeneration >= rt.gen && st.UpdatedReplicas == want && st.AvailableReplicas == want && st.Replicas == want {
					return nil
				}
			} else {
				ready := false
				for _, c := range st.Conditions {
					if c.Type == "Ready" {
						ready, last = c.Status == "True", strings.TrimSpace(c.Reason+" "+c.Message)
					}
				}
				sawNotReady = sawNotReady || !ready
				// without status.observedGeneration a Ready=True can still be the old revision: wait for a not-ready
				// phase first, unless the patch changed nothing (same generation)
				fresh := st.ObservedGeneration >= rt.gen || (st.ObservedGeneration == 0 && (sawNotReady || rt.gen == prevGen))
				if ready && fresh {
					return nil
				}
			}
		} else if ctx.Err() == nil {
			last = err.Error()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s/%s %.0f sn içinde hazır olmadı (%s)", rt.s.Kind, rt.s.Name, rt.s.ReadyTimeoutS, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sweepPoll):
		}
	}
}

// Restore writes the original args back once, after the last variant. It does not wait for the rollout.
func (rt *openshiftRuntime) Restore(ctx context.Context) error {
	if !rt.patched {
		return nil
	}
	orig := rt.Orig
	if !rt.hadArgs {
		orig = nil
	} else if orig == nil {
		orig = []string{}
	}
	if err := rt.patch(ctx, orig); err != nil {
		return err
	}
	rt.patched = false
	return nil
}

// The resource lives on between variants: nothing to remove, no container log, readiness is the rollout.
func (rt *openshiftRuntime) Alive(context.Context, string) bool       { return true }
func (rt *openshiftRuntime) Logs(context.Context, string, int) string { return "" }
func (rt *openshiftRuntime) Remove(context.Context, string)           {}
func (rt *openshiftRuntime) URL(SweepServer) string                   { return "" }
