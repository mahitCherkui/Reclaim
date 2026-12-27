package main

import (
	"fmt"
	"io"
	"time"

	reclaimv1 "github.com/mahitCherkui/reclaim/operator/api/v1alpha1"
)

// printExplain writes, for each pod or only the named one, the last decision and the evidence for it,
// as the operator recorded them.
func printExplain(w io.Writer, policies []reclaimv1.ReclaimPolicy, pod string, now time.Time) error {
	found := false
	for _, p := range policies {
		for _, s := range p.Status.Pods {
			if pod != "" && s.Name != pod {
				continue
			}
			found = true
			fmt.Fprintf(w, "%s/%s (policy %s)\n", p.Namespace, s.Name, p.Name)
			fmt.Fprintf(w, "  now       %s; request %s, originally %s\n", describe(s, now), size(value(s.Request)), size(value(s.OriginalRequest)))
			if s.Decision == "" {
				fmt.Fprintln(w, "  decision  none yet")
			} else {
				ago := ""
				if s.DecidedAt != nil {
					ago = fmt.Sprintf(" (%s ago)", now.Sub(s.DecidedAt.Time).Round(time.Second))
				}
				fmt.Fprintf(w, "  decision  %s%s\n", s.Decision, ago)
			}
			if s.GrowthCause != "" && s.GrowthConfidencePercent > 0 {
				rate := ""
				if v := value(s.GrowthPerHour); v != 0 {
					rate = fmt.Sprintf(", %.1f MiB per hour", float64(v)/(1<<20))
				}
				fmt.Fprintf(w, "  growth    %s, %d%% confidence%s; evidence, not proof\n", s.GrowthCause, s.GrowthConfidencePercent, rate)
			}
		}
	}
	if !found {
		if pod != "" {
			return fmt.Errorf("no policy manages a pod %q", pod)
		}
		_, err := fmt.Fprintln(w, "no managed pods found")
		return err
	}
	return nil
}
