package main

import (
	"context"
	"net/http"
	"path"
	"strings"

	"github.com/mrchypark/rhiza/pkg/managedruntime"
	"github.com/mrchypark/rhiza/pkg/network"
)

// Never allow ServeMux to redirect a noncanonical challenge to the operator
// endpoint, or a request in the recovery namespace into a business route.
func managedGuardHandler(app http.Handler, probe func(context.Context, string, string) (network.RecoveryProbe, error)) http.Handler {
	guard := managedruntime.GuardProbeHandler(app, probe)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const endpoint = "/recovery/probe"
		p := r.URL.Path
		if strings.HasPrefix(p, "/recovery/") || path.Clean(p) == endpoint {
			if p != endpoint || r.URL.EscapedPath() != endpoint || r.Method != http.MethodGet || len(r.Header.Values("Authorization")) != 1 {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		guard.ServeHTTP(w, r)
	})
}
