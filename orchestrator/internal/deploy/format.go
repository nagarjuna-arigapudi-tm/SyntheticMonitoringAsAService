package deploy

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ClusterRef identifies the cluster in a package's instructions.
type ClusterRef struct {
	Provider      string
	Cluster       string
	Region        string // AWS region / GCP location
	Project       string
	ResourceGroup string
	Subscription  string
}

func (p *Package) header(c ClusterRef, secretInside bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# synmon-aas monitoring center %q for %s", p.Center, providerName(p.Provider))
	if c.Cluster != "" {
		fmt.Fprintf(&b, " cluster %s", c.Cluster)
	}
	fmt.Fprintf(&b, "\n# Generated %s by the synmon orchestrator. Namespace: %s\n", time.Now().UTC().Format(time.RFC3339), p.Namespace)
	if secretInside {
		b.WriteString("# CONTAINS CREDENTIALS (center shared key / client key): treat like a password,\n# send through an encrypted channel and delete after applying.\n")
	}
	for _, n := range p.Notes {
		b.WriteString("# NOTE: " + n + "\n")
	}
	return b.String()
}

func providerName(p string) string {
	switch p {
	case AWS:
		return "Amazon EKS"
	case GCP:
		return "Google GKE"
	case Azure:
		return "Azure AKS"
	}
	return "Kubernetes"
}

func (p *Package) hasSecret() bool {
	for _, o := range p.Objects {
		if o["kind"] == "Secret" {
			if d, _ := o["data"].(map[string]any); len(d) > 0 {
				for _, v := range d {
					if v != "<redacted>" {
						return true
					}
				}
			}
		}
	}
	return false
}

// YAML renders the package as kubectl-ready YAML.
func (p *Package) YAML(c ClusterRef) string {
	return p.header(c, p.hasSecret()) + "# Apply: kubectl apply --server-side --field-manager=" + FieldManager + " -f <this file>\n---\n" + ToYAML(p.Objects)
}

// JSON renders the package as a v1 List.
func (p *Package) JSON() ([]byte, error) {
	items := make([]any, len(p.Objects))
	for i, o := range p.Objects {
		items[i] = o
	}
	return json.MarshalIndent(map[string]any{"apiVersion": "v1", "kind": "List", "items": items}, "", "  ")
}

// credentialsCommand is the CLI that writes a kubeconfig for the cluster.
func credentialsCommand(c ClusterRef) string {
	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	switch c.Provider {
	case AWS:
		return fmt.Sprintf("aws eks update-kubeconfig --name %s --region %s", q(c.Cluster), q(c.Region))
	case GCP:
		return fmt.Sprintf("gcloud container clusters get-credentials %s --location %s --project %s", q(c.Cluster), q(c.Region), q(c.Project))
	case Azure:
		return fmt.Sprintf("az aks get-credentials --resource-group %s --name %s --subscription %s --overwrite-existing && kubelogin convert-kubeconfig -l azurecli",
			q(c.ResourceGroup), q(c.Cluster), q(c.Subscription))
	}
	return ""
}

// Script renders a self-contained bash installer: plain text (mail-friendly,
// no archive), it optionally fetches cluster credentials with the cloud CLI,
// server-side-applies the manifests and waits for the rollout.
func (p *Package) Script(c ClusterRef) string {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString(p.header(c, p.hasSecret()))
	fmt.Fprintf(&b, `#
# Usage: ./deploy-%[1]s.sh [--get-credentials] [--dry-run] [--context <kubectl context>]
#   --get-credentials  first run: %[2]s
#   --dry-run          server-side validation only (admission included), nothing is changed
set -euo pipefail
# ${A[@]+"${A[@]}"} keeps empty arrays safe under set -u on bash 3.2 (macOS).
CTX=(); DRY=(); GETCREDS=0
while [ $# -gt 0 ]; do
  case "$1" in
    --get-credentials) GETCREDS=1 ;;
    --dry-run) DRY=(--dry-run=server) ;;
    --context) CTX=(--context "$2"); shift ;;
    -h|--help) sed -n '2,/^set -euo/p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac; shift
done
command -v kubectl >/dev/null || { echo "kubectl is required" >&2; exit 1; }
`, p.Center, orNone(credentialsCommand(c)))
	if cmd := credentialsCommand(c); cmd != "" {
		fmt.Fprintf(&b, "if [ \"$GETCREDS\" = 1 ]; then %s; fi\n", cmd)
	}
	fmt.Fprintf(&b, "kubectl ${CTX[@]+\"${CTX[@]}\"} apply --server-side --force-conflicts --field-manager=%s ${DRY[@]+\"${DRY[@]}\"} -f - <<'SYNMON_MANIFESTS'\n", FieldManager)
	b.WriteString(ToYAML(p.Objects))
	b.WriteString("SYNMON_MANIFESTS\n")
	fmt.Fprintf(&b, `if [ -z "${DRY[*]-}" ]; then
  kubectl ${CTX[@]+"${CTX[@]}"} -n %[1]s rollout status deployment/%[2]s --timeout=600s
  kubectl ${CTX[@]+"${CTX[@]}"} -n %[1]s get pods -l %[3]s=%[4]s -o wide
fi
`, p.Namespace, workerName, labelCenter, p.Center)
	return b.String()
}

func orNone(s string) string {
	if s == "" {
		return "(not applicable: use your own kubeconfig)"
	}
	return s
}
