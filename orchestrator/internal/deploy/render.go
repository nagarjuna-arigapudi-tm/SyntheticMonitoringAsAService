package deploy

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/synmon-aas/orchestrator/internal/version"
)

// Providers.
const (
	AWS        = "aws"        // Amazon EKS
	GCP        = "gcp"        // Google Kubernetes Engine (Standard or Autopilot)
	Azure      = "azure"      // Azure Kubernetes Service
	Kubernetes = "kubernetes" // any conformant cluster (bearer token)
)

// ResourceKind is the cost-tracking kind for workers on each provider.
func ResourceKind(provider string) string {
	switch provider {
	case AWS:
		return "eks"
	case GCP:
		return "gke"
	case Azure:
		return "aks"
	}
	return "k8s"
}

// PackageOptions shape the monitoring-center package. Zero values get
// sensible defaults (see withDefaults).
type PackageOptions struct {
	Namespace    string            `json:"namespace,omitempty"`
	Image        string            `json:"image,omitempty"` // full image reference; pin a digest in production
	Replicas     int               `json:"replicas,omitempty"`
	Capacity     int               `json:"capacity,omitempty"` // concurrent runs per worker
	Kinds        []string          `json:"kinds,omitempty"`    // api, ui
	CPU          string            `json:"cpu,omitempty"`
	Memory       string            `json:"memory,omitempty"`
	MemoryLimit  string            `json:"memoryLimit,omitempty"`
	Controllers  []string          `json:"controllers,omitempty"` // liaison URLs of both sites
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	Autoscale    *Autoscale        `json:"autoscale,omitempty"`
	SpotNodes    bool              `json:"spotNodes,omitempty"` // schedule on spot / preemptible capacity
	// WorkloadIdentity gives worker pods a cloud identity (IAM role ARN, GCP
	// service account email or Azure managed identity client id), e.g. for
	// local:/env: secrets read from a cloud secret store. Usually not needed.
	WorkloadIdentity string `json:"workloadIdentity,omitempty"`
	// ExternalSecret: do not ship the Secret; it is provided by the External
	// Secrets Operator / Secrets Store CSI driver under the name synmon-center
	// with keys SYNMON_SHARED_KEY, tls.crt, tls.key[, ca.crt].
	ExternalSecret bool `json:"externalSecret,omitempty"`
	// AllowMetadata disables the cloud-metadata egress block (not recommended).
	AllowMetadata bool `json:"allowMetadata,omitempty"`
	// EgressDenyCIDRs are additional destinations workers may not reach
	// (e.g. the VPC / VNet ranges, so checks cannot probe internal services).
	EgressDenyCIDRs []string `json:"egressDenyCIDRs,omitempty"`
	// WritableRootFS turns off readOnlyRootFilesystem for unusual browsers.
	WritableRootFS bool `json:"writableRootFS,omitempty"`
}

// Autoscale adds a HorizontalPodAutoscaler.
type Autoscale struct {
	Min       int `json:"min"`
	Max       int `json:"max"`
	CPUTarget int `json:"cpuTarget,omitempty"` // percent, default 70
}

// Credentials are what the center needs to talk to the liaison.
type Credentials struct {
	SharedKey string // base64 shared key
	TLSCert   string // PEM client certificate (optional if the liaison does not require mTLS)
	TLSKey    string
	ServerCA  string // PEM CA of the liaison's server certificate ("" = public CA)
}

// DefaultImage is used when neither the options nor the target set one.
var DefaultImage = "synmon-monitoring-center:0.1.0"

func (o PackageOptions) withDefaults(center string) PackageOptions {
	if o.Namespace == "" {
		o.Namespace = "synmon-center-" + strings.ToLower(center)
	}
	if o.Image == "" {
		o.Image = DefaultImage
	}
	if o.Replicas <= 0 {
		o.Replicas = 2
	}
	if o.Capacity <= 0 {
		o.Capacity = 4
	}
	if len(o.Kinds) == 0 {
		o.Kinds = []string{"api", "ui"}
	}
	if o.CPU == "" {
		o.CPU = "1"
	}
	if o.Memory == "" {
		o.Memory = "2Gi"
	}
	if o.MemoryLimit == "" {
		o.MemoryLimit = "3Gi"
	}
	if o.Autoscale != nil && o.Autoscale.CPUTarget == 0 {
		o.Autoscale.CPUTarget = 70
	}
	return o
}

// Validate checks options that would produce a broken package.
func (o PackageOptions) Validate() error {
	var errs []string
	if len(o.Controllers) == 0 {
		errs = append(errs, "controllers: at least one liaison URL is required (set SYNMON_CENTER_CONTROLLERS on the api service or pass controllers)")
	}
	for _, c := range o.Controllers {
		if !strings.HasPrefix(c, "https://") {
			errs = append(errs, fmt.Sprintf("controller %q must be https:// on a public cloud", c))
		}
	}
	if o.Autoscale != nil && (o.Autoscale.Min < 1 || o.Autoscale.Max < o.Autoscale.Min) {
		errs = append(errs, "autoscale: need 1 <= min <= max")
	}
	for _, k := range o.Kinds {
		if k != "api" && k != "ui" {
			errs = append(errs, "kinds may contain only api and ui")
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func cpuCores(s string) float64 {
	var f float64
	if strings.HasSuffix(s, "m") {
		fmt.Sscanf(strings.TrimSuffix(s, "m"), "%g", &f)
		return f / 1000
	}
	fmt.Sscanf(s, "%g", &f)
	return f
}

func memGiB(s string) float64 {
	var f float64
	units := map[string]float64{"Gi": 1, "Mi": 1.0 / 1024, "G": 0.931, "M": 0.000931}
	for suf, m := range units {
		if strings.HasSuffix(s, suf) {
			fmt.Sscanf(strings.TrimSuffix(s, suf), "%g", &f)
			return f * m
		}
	}
	fmt.Sscanf(s, "%g", &f)
	return f / (1 << 30)
}

const (
	labelPartOf  = "app.kubernetes.io/part-of"
	labelName    = "app.kubernetes.io/name"
	labelManaged = "app.kubernetes.io/managed-by"
	labelCenter  = "synmon.io/center"
	labelVersion = "app.kubernetes.io/version"
	workerName   = "synmon-worker"
	secretName   = "synmon-center"
)

// Package is a rendered deployment package.
type Package struct {
	Center    string   `json:"center"`
	Provider  string   `json:"provider"`
	Namespace string   `json:"namespace"`
	Objects   []Object `json:"objects"`
	Notes     []string `json:"notes,omitempty"`
}

// Render builds the manifests for one monitoring center on a provider.
func Render(provider, center, region string, creds Credentials, opts PackageOptions) (*Package, error) {
	opts = opts.withDefaults(center)
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	ns := opts.Namespace
	common := map[string]any{labelPartOf: "synmon-aas", labelManaged: "synmon-orchestrator", labelCenter: center, labelVersion: releaseOf(opts.Image)}
	labels := func(extra map[string]any) map[string]any {
		m := map[string]any{}
		for k, v := range common {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	md := func(name string, extra map[string]any) map[string]any {
		return map[string]any{"name": name, "namespace": ns, "labels": labels(extra)}
	}
	var notes []string
	pkg := &Package{Center: center, Provider: provider, Namespace: ns}

	// Namespace: Pod Security Admission "restricted" is enforced.
	pkg.Objects = append(pkg.Objects, Object{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{
		"name": ns,
		"labels": labels(map[string]any{
			"pod-security.kubernetes.io/enforce": "restricted", "pod-security.kubernetes.io/enforce-version": "latest",
			"pod-security.kubernetes.io/audit": "restricted", "pod-security.kubernetes.io/warn": "restricted",
		}),
	}})

	// ServiceAccount: no API token mounted; optional cloud workload identity.
	sa := Object{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": md(workerName, nil), "automountServiceAccountToken": false}
	podLabels := map[string]any{labelName: workerName, labelPartOf: "synmon-aas", labelCenter: center}
	if opts.WorkloadIdentity != "" {
		ann := map[string]any{}
		switch provider {
		case AWS:
			ann["eks.amazonaws.com/role-arn"] = opts.WorkloadIdentity
		case GCP:
			ann["iam.gke.io/gcp-service-account"] = opts.WorkloadIdentity
		case Azure:
			ann["azure.workload.identity/client-id"] = opts.WorkloadIdentity
			podLabels["azure.workload.identity/use"] = "true"
		}
		sa["metadata"].(map[string]any)["annotations"] = ann
	}
	pkg.Objects = append(pkg.Objects, sa)

	resource, _ := json.Marshal(map[string]any{"cpu": cpuCores(opts.CPU), "memoryGiB": round2(memGiB(opts.Memory)), "replicas": 1})
	cm := map[string]any{
		"SYNMON_CENTER":         center,
		"SYNMON_CONTROLLERS":    strings.Join(opts.Controllers, ","),
		"SYNMON_CAPACITY":       fmt.Sprint(opts.Capacity),
		"SYNMON_KINDS":          strings.Join(opts.Kinds, ","),
		"SYNMON_RESOURCE_KIND":  ResourceKind(provider),
		"SYNMON_RESOURCE":       string(resource),
		"SYNMON_BLOCK_METADATA": fmt.Sprint(!opts.AllowMetadata),
		"SYNMON_CONFIG_VERSION": fmt.Sprint(version.Config),
	}
	pkg.Objects = append(pkg.Objects, Object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": md(secretName, nil), "data": cm})

	secretKeys := []string{"SYNMON_SHARED_KEY"}
	if creds.TLSCert != "" {
		secretKeys = append(secretKeys, "tls.crt", "tls.key")
	}
	if creds.ServerCA != "" {
		secretKeys = append(secretKeys, "ca.crt")
	}
	secretHash := ""
	if !opts.ExternalSecret {
		if creds.SharedKey == "" {
			return nil, fmt.Errorf("no shared key for center %s", center)
		}
		data := map[string]any{"SYNMON_SHARED_KEY": b64(creds.SharedKey)}
		if creds.TLSCert != "" {
			data["tls.crt"], data["tls.key"] = b64(creds.TLSCert), b64(creds.TLSKey)
		}
		if creds.ServerCA != "" {
			data["ca.crt"] = b64(creds.ServerCA)
		}
		h := sha256.New()
		for _, k := range sortedKeys(data) {
			h.Write([]byte(k + "=" + data[k].(string) + "\n"))
		}
		secretHash = hex.EncodeToString(h.Sum(nil))[:16]
		pkg.Objects = append(pkg.Objects, Object{"apiVersion": "v1", "kind": "Secret", "type": "Opaque", "metadata": md(secretName, nil), "data": data})
	} else {
		notes = append(notes, fmt.Sprintf("externalSecret: create Secret %s/%s with keys %s (External Secrets Operator or Secrets Store CSI driver) before the pods can start", ns, secretName, strings.Join(secretKeys, ", ")))
	}

	// Pod template.
	env := []any{
		map[string]any{"name": "SYNMON_WORKER_ID", "valueFrom": map[string]any{"fieldRef": map[string]any{"fieldPath": "metadata.name"}}},
		map[string]any{"name": "SYNMON_SHARED_KEY", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": secretName, "key": "SYNMON_SHARED_KEY"}}},
		map[string]any{"name": "SYNMON_SHUTDOWN_GRACE_MS", "value": "45000"},
		map[string]any{"name": "HOME", "value": "/tmp"},
	}
	mounts := []any{
		map[string]any{"name": "tmp", "mountPath": "/tmp"},
		map[string]any{"name": "shm", "mountPath": "/dev/shm"},
	}
	volumes := []any{
		map[string]any{"name": "tmp", "emptyDir": map[string]any{"sizeLimit": "1Gi"}},
		map[string]any{"name": "shm", "emptyDir": map[string]any{"medium": "Memory", "sizeLimit": "512Mi"}},
	}
	if creds.TLSCert != "" || opts.ExternalSecret {
		env = append(env,
			map[string]any{"name": "SYNMON_TLS_CERT", "value": "/certs/tls.crt"},
			map[string]any{"name": "SYNMON_TLS_KEY", "value": "/certs/tls.key"})
		items := []any{map[string]any{"key": "tls.crt", "path": "tls.crt"}, map[string]any{"key": "tls.key", "path": "tls.key"}}
		if creds.ServerCA != "" {
			env = append(env, map[string]any{"name": "SYNMON_CA", "value": "/certs/ca.crt"})
			items = append(items, map[string]any{"key": "ca.crt", "path": "ca.crt"})
		}
		mounts = append(mounts, map[string]any{"name": "certs", "mountPath": "/certs", "readOnly": true})
		volumes = append(volumes, map[string]any{"name": "certs", "secret": map[string]any{"secretName": secretName, "defaultMode": 0o440, "items": items}})
	}
	nodeSel := map[string]any{"kubernetes.io/os": "linux"}
	for k, v := range opts.NodeSelector {
		nodeSel[k] = v
	}
	var tolerations []any
	if opts.SpotNodes {
		switch provider {
		case AWS:
			nodeSel["eks.amazonaws.com/capacityType"] = "SPOT"
		case GCP:
			nodeSel["cloud.google.com/gke-spot"] = "true"
		case Azure:
			nodeSel["kubernetes.azure.com/scalesetpriority"] = "spot"
			tolerations = append(tolerations, map[string]any{"key": "kubernetes.azure.com/scalesetpriority", "operator": "Equal", "value": "spot", "effect": "NoSchedule"})
		}
		notes = append(notes, "spotNodes: runs may be interrupted when the cloud reclaims capacity; the liaison requeues them on surviving workers")
	}
	sel := map[string]any{labelName: workerName, labelCenter: center}
	spread := func(key string) map[string]any {
		return map[string]any{"maxSkew": 1, "topologyKey": key, "whenUnsatisfiable": "ScheduleAnyway", "labelSelector": map[string]any{"matchLabels": sel}}
	}
	podSpec := map[string]any{
		"serviceAccountName":            workerName,
		"automountServiceAccountToken":  opts.WorkloadIdentity != "" && provider != GCP, // IRSA / Azure WI project their own token
		"terminationGracePeriodSeconds": 60,
		"nodeSelector":                  nodeSel,
		"topologySpreadConstraints":     []any{spread("topology.kubernetes.io/zone"), spread("kubernetes.io/hostname")},
		"securityContext": map[string]any{
			"runAsNonRoot": true, "runAsUser": 10001, "runAsGroup": 10001, "fsGroup": 10001,
			"seccompProfile": map[string]any{"type": "RuntimeDefault"},
		},
		"containers": []any{map[string]any{
			"name":            "worker",
			"image":           opts.Image,
			"imagePullPolicy": "IfNotPresent",
			"envFrom":         []any{map[string]any{"configMapRef": map[string]any{"name": secretName}}},
			"env":             env,
			"ports":           []any{map[string]any{"containerPort": 9090, "name": "metrics"}},
			"resources": map[string]any{
				"requests": map[string]any{"cpu": opts.CPU, "memory": opts.Memory, "ephemeral-storage": "1Gi"},
				"limits":   map[string]any{"memory": opts.MemoryLimit, "ephemeral-storage": "2Gi"},
			},
			"readinessProbe": map[string]any{"httpGet": map[string]any{"path": "/readyz", "port": 9090}, "periodSeconds": 10, "failureThreshold": 9},
			"livenessProbe":  map[string]any{"httpGet": map[string]any{"path": "/healthz", "port": 9090}, "periodSeconds": 15},
			"securityContext": map[string]any{
				"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": !opts.WritableRootFS, "runAsNonRoot": true,
				"capabilities": map[string]any{"drop": []any{"ALL"}},
			},
			"volumeMounts": mounts,
		}},
		"volumes": volumes,
	}
	if len(tolerations) > 0 {
		podSpec["tolerations"] = tolerations
	}
	annotations := map[string]any{"prometheus.io/scrape": "true", "prometheus.io/port": "9090"}
	if secretHash != "" {
		annotations["synmon.io/credentials-hash"] = secretHash // new key or cert => rolling restart
	}
	cmJSON, _ := json.Marshal(cm)
	annotations["synmon.io/config-hash"] = fmt.Sprintf("%x", sha256.Sum256(cmJSON))[:16]
	dep := Object{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": md(workerName, map[string]any{labelName: workerName}),
		"spec": map[string]any{
			"replicas":                opts.Replicas,
			"revisionHistoryLimit":    3,
			"progressDeadlineSeconds": 600,
			"strategy":                map[string]any{"type": "RollingUpdate", "rollingUpdate": map[string]any{"maxUnavailable": 0, "maxSurge": 1}},
			"selector":                map[string]any{"matchLabels": sel},
			"template":                map[string]any{"metadata": map[string]any{"labels": podLabels, "annotations": annotations}, "spec": podSpec},
		}}
	pkg.Objects = append(pkg.Objects, dep)

	pkg.Objects = append(pkg.Objects, Object{"apiVersion": "policy/v1", "kind": "PodDisruptionBudget", "metadata": md(workerName, nil),
		"spec": map[string]any{"maxUnavailable": 1, "selector": map[string]any{"matchLabels": sel}}})

	if opts.Autoscale != nil {
		pkg.Objects = append(pkg.Objects, Object{"apiVersion": "autoscaling/v2", "kind": "HorizontalPodAutoscaler", "metadata": md(workerName, nil),
			"spec": map[string]any{
				"scaleTargetRef": map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": workerName},
				"minReplicas":    opts.Autoscale.Min, "maxReplicas": opts.Autoscale.Max,
				"metrics": []any{map[string]any{"type": "Resource", "resource": map[string]any{"name": "cpu",
					"target": map[string]any{"type": "Utilization", "averageUtilization": opts.Autoscale.CPUTarget}}}},
			}})
		// The HPA owns the replica count from now on.
		delete(dep["spec"].(map[string]any), "replicas")
	}

	// NetworkPolicy: nothing may connect in except metrics scrapers; egress
	// to everything but link-local (cloud metadata, EKS Pod Identity agent)
	// and the extra denied ranges.
	except := []any{"169.254.0.0/16"}
	if opts.AllowMetadata {
		except = nil
	}
	if opts.WorkloadIdentity != "" && provider == GCP {
		except = nil // GKE Workload Identity is served by the metadata server
		notes = append(notes, "GKE Workload Identity needs 169.254.169.254; the egress policy allows it (the worker's own egress guard still blocks jobs from reaching it)")
	}
	for _, c := range opts.EgressDenyCIDRs {
		except = append(except, c)
	}
	ipv4 := map[string]any{"cidr": "0.0.0.0/0"}
	if len(except) > 0 {
		ipv4["except"] = except
	}
	pkg.Objects = append(pkg.Objects, Object{"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": md(workerName, nil),
		"spec": map[string]any{
			"podSelector": map[string]any{"matchLabels": sel},
			"policyTypes": []any{"Ingress", "Egress"},
			"ingress": []any{map[string]any{
				"from":  []any{map[string]any{"namespaceSelector": map[string]any{}}},
				"ports": []any{map[string]any{"port": 9090, "protocol": "TCP"}},
			}},
			"egress": []any{
				map[string]any{"ports": []any{map[string]any{"port": 53, "protocol": "UDP"}, map[string]any{"port": 53, "protocol": "TCP"}},
					"to": []any{map[string]any{"namespaceSelector": map[string]any{}}}},
				map[string]any{"to": []any{map[string]any{"ipBlock": ipv4}}},
			},
		}})
	switch provider {
	case AWS:
		notes = append(notes, "EKS: NetworkPolicy needs the VPC CNI network policy agent (enableNetworkPolicy=true) or Calico/Cilium")
	case Azure:
		notes = append(notes, "AKS: NetworkPolicy needs --network-policy azure|cilium|calico on the cluster")
	case GCP:
		notes = append(notes, "GKE: NetworkPolicy is enforced with Dataplane V2 (default on Autopilot)")
	}
	pkg.Notes = notes
	return pkg, nil
}

// releaseOf returns the image tag (the worker release) for the version label.
func releaseOf(image string) string {
	ref := image
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[i+1:]
	}
	return "latest"
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func round2(f float64) float64 { return float64(int(f*100+0.5)) / 100 }

// Redacted returns a copy with Secret data replaced, for previews and history.
func (p *Package) Redacted() *Package {
	c := *p
	c.Objects = make([]Object, len(p.Objects))
	for i, o := range p.Objects {
		if o["kind"] == "Secret" {
			cp := Object{}
			for k, v := range o {
				cp[k] = v
			}
			data := map[string]any{}
			if d, ok := o["data"].(map[string]any); ok {
				keys := make([]string, 0, len(d))
				for k := range d {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					data[k] = "<redacted>"
				}
			}
			cp["data"] = data
			c.Objects[i] = cp
			continue
		}
		c.Objects[i] = o
	}
	return &c
}
