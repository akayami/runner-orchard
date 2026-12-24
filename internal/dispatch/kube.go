package dispatch

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	managedByLabel = "app.kubernetes.io/managed-by"
	dispatchLabel  = "orchard/dispatch"
	saDir          = "/var/run/secrets/kubernetes.io/serviceaccount"
)

var orchardEnv = map[string]bool{
	"ORCHARD_CLAIM_URL":   true,
	"ORCHARD_CLAIM_TOKEN": true,
	"ORCHARD_DISPATCH":    true,
}

// Kube starts one-shot batch/v1 Jobs for the Kubernetes hosts, over plain
// net/http with the service account credentials.
type Kube struct {
	Base      string // https://host:port
	Namespace string
	Token     func() (string, error) // re-read for every request
	Client    *http.Client
	Template  json.RawMessage // PodTemplateSpec
	ClaimURL  string
}

// InCluster builds a client from the service account mounted in a pod.
func InCluster(namespace string, template json.RawMessage, claimURL string) (*Kube, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("dispatch: not in a cluster: KUBERNETES_SERVICE_HOST/PORT unset")
	}
	ca, err := os.ReadFile(filepath.Join(saDir, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("dispatch: read cluster CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("dispatch: cluster CA is not a valid certificate")
	}
	tokenPath := filepath.Join(saDir, "token")
	if _, err := os.ReadFile(tokenPath); err != nil {
		return nil, fmt.Errorf("dispatch: read service account token: %w", err)
	}
	return &Kube{
		Base:      "https://" + net.JoinHostPort(host, port),
		Namespace: namespace,
		Token: func() (string, error) {
			b, err := os.ReadFile(tokenPath)
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(string(b)), nil
		},
		Template: template,
		ClaimURL: claimURL,
		Client: &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (k *Kube) client() *http.Client {
	if k.Client != nil {
		return k.Client
	}
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// do sends one request. Errors never carry response bodies or tokens.
func (k *Kube) do(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	token, err := k.Token()
	if err != nil {
		return nil, fmt.Errorf("dispatch: kube token: %w", err)
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.Base+path, rd)
	if err != nil {
		return nil, fmt.Errorf("dispatch: kube request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := k.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("dispatch: kube %s: %w", method, err)
	}
	return resp, nil
}

// Start creates the Job for one dispatch. HTTP 409 means it already exists.
func (k *Kube) Start(ctx context.Context, dispatchID int64, runnerName, claimToken string) error {
	job, err := k.jobObject(dispatchID, runnerName, claimToken)
	if err != nil {
		return err
	}
	resp, err := k.do(ctx, http.MethodPost,
		"/apis/batch/v1/namespaces/"+url.PathEscape(k.Namespace)+"/jobs", job)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return nil
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("dispatch: kube start: HTTP %d", resp.StatusCode)
	}
	return nil
}

// jobObject builds the batch/v1 Job from the pod template.
func (k *Kube) jobObject(dispatchID int64, runnerName, claimToken string) ([]byte, error) {
	tpl, err := k.podTemplate(dispatchID, claimToken)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata": map[string]any{
			"name":   runnerName,
			"labels": kubeLabels(dispatchID),
		},
		"spec": map[string]any{
			"backoffLimit":            0,
			"ttlSecondsAfterFinished": 300,
			"activeDeadlineSeconds":   21600,
			"template":                tpl,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("dispatch: kube job: %w", err)
	}
	return body, nil
}

// podTemplate copies the configured template and adds labels, restart policy
// and the claim environment on the runner container. Unknown fields survive.
func (k *Kube) podTemplate(dispatchID int64, claimToken string) (map[string]any, error) {
	var tpl map[string]any
	if err := json.Unmarshal(k.Template, &tpl); err != nil || tpl == nil {
		return nil, errors.New("dispatch: pod template is not a JSON object")
	}
	meta, _ := tpl["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
		tpl["metadata"] = meta
	}
	labels, _ := meta["labels"].(map[string]any)
	if labels == nil {
		labels = map[string]any{}
		meta["labels"] = labels
	}
	for key, value := range kubeLabels(dispatchID) {
		labels[key] = value
	}
	spec, _ := tpl["spec"].(map[string]any)
	if spec == nil {
		return nil, errors.New("dispatch: pod template has no spec")
	}
	spec["restartPolicy"] = "Never"
	containers, _ := spec["containers"].([]any)
	for _, c := range containers {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := cm["name"].(string); name != "runner" {
			continue
		}
		var env []any
		if old, ok := cm["env"].([]any); ok {
			for _, e := range old {
				em, ok := e.(map[string]any)
				if !ok {
					continue
				}
				if n, _ := em["name"].(string); !orchardEnv[n] {
					env = append(env, e)
				}
			}
		}
		env = append(env,
			map[string]any{"name": "ORCHARD_CLAIM_URL", "value": k.ClaimURL},
			map[string]any{"name": "ORCHARD_CLAIM_TOKEN", "value": claimToken},
			map[string]any{"name": "ORCHARD_DISPATCH", "value": strconv.FormatInt(dispatchID, 10)},
		)
		cm["env"] = env
		break
	}
	return tpl, nil
}

func kubeLabels(dispatchID int64) map[string]string {
	return map[string]string{
		managedByLabel: "runner-orchard",
		dispatchLabel:  strconv.FormatInt(dispatchID, 10),
	}
}

// KubeJob is one dispatch Job as seen by List.
type KubeJob struct {
	Name     string
	Finished bool
}

// List returns the dispatch jobs by label selector. A truncated or failed
// list is an error, never an empty result.
func (k *Kube) List(ctx context.Context) (map[int64]KubeJob, error) {
	sel := url.Values{"labelSelector": {managedByLabel + "=runner-orchard"}}.Encode()
	resp, err := k.do(ctx, http.MethodGet,
		"/apis/batch/v1/namespaces/"+url.PathEscape(k.Namespace)+"/jobs?"+sel, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("dispatch: kube list: HTTP %d", resp.StatusCode)
	}
	var list struct {
		Metadata struct {
			RemainingItemCount *int64 `json:"remainingItemCount"`
		} `json:"metadata"`
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&list); err != nil {
		return nil, fmt.Errorf("dispatch: kube list: %w", err)
	}
	if list.Metadata.RemainingItemCount != nil && *list.Metadata.RemainingItemCount > 0 {
		return nil, errors.New("dispatch: kube list: truncated")
	}
	out := make(map[int64]KubeJob, len(list.Items))
	for _, it := range list.Items {
		id, err := strconv.ParseInt(it.Metadata.Labels[dispatchLabel], 10, 64)
		if err != nil {
			continue
		}
		finished := false
		for _, c := range it.Status.Conditions {
			if (c.Type == "Complete" || c.Type == "Failed") && c.Status == "True" {
				finished = true
			}
		}
		out[id] = KubeJob{Name: it.Metadata.Name, Finished: finished}
	}
	return out, nil
}

// Delete removes a Job; 404 counts as success.
func (k *Kube) Delete(ctx context.Context, name string) error {
	resp, err := k.do(ctx, http.MethodDelete,
		"/apis/batch/v1/namespaces/"+url.PathEscape(k.Namespace)+"/jobs/"+
			url.PathEscape(name)+"?propagationPolicy=Background", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode/100 == 2 {
		return nil
	}
	return fmt.Errorf("dispatch: kube delete: HTTP %d", resp.StatusCode)
}

// ValidateTemplate checks that the template is a pod spec with a container
// named runner.
func ValidateTemplate(raw json.RawMessage) error {
	var tpl struct {
		Spec struct {
			Containers []struct {
				Name string `json:"name"`
			} `json:"containers"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &tpl); err != nil {
		return fmt.Errorf("dispatch: pod template: %w", err)
	}
	for _, c := range tpl.Spec.Containers {
		if c.Name == "runner" {
			return nil
		}
	}
	return errors.New(`dispatch: pod template: no container named "runner"`)
}
