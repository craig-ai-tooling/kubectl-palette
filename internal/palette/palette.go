// Package palette is a small client for the Palette API calls the plugin needs.
//
// The API session is the OIDC refresh token sent as a raw Authorization header (no Bearer).
package palette

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ErrRejected reports a 401 that renewing the session did not cure.
var ErrRejected = errors.New("session rejected (401)")

// ErrForbidden reports a 403: the session is valid and lacks the permission.
var ErrForbidden = errors.New("HTTP 403")

// ErrNotFound is returned for a 404, for example a cluster without OIDC.
var ErrNotFound = errors.New("not found")

// Client calls the Palette API.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	// Token returns the current API session token.
	Token func() (string, error)
	// Renew is called once after a 401 with the rejected token and returns a replacement.
	Renew func(ctx context.Context, rejected string) (string, error)
}

// ClusterMeta is one item of the dashboard metadata listing.
type ClusterMeta struct {
	Name        string `json:"name"`
	UID         string `json:"uid"`
	Annotations map[string]string
	Deletion    string
}

// HostClusterAnnotation is set on a virtual cluster. Its value is the UID of the cluster
// that hosts it.
const HostClusterAnnotation = "hostClusterUid"

// HostUID returns the UID of the hosting cluster, empty for a cluster that is not virtual.
func (m ClusterMeta) HostUID() string { return strings.TrimSpace(m.Annotations[HostClusterAnnotation]) }

// Project is a project's uid and name.
type Project struct {
	UID  string
	Name string
}

// deniedCodes are the error codes Palette uses for a permission refusal. It sends them
// with status 403 and also with 500 (seen 12/14/26).
var deniedCodes = map[string]bool{"AccessDenied": true, "ResourceAccessDenied": true, "OperationForbidden": true}

// deniedCode returns the "code" of an error body when it is a permission code, else "".
func deniedCode(body []byte) string {
	var e struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(body, &e) != nil || !deniedCodes[e.Code] {
		return ""
	}
	return e.Code
}

// do sends one request, with a single renew-and-retry on 401.
func (c *Client) do(ctx context.Context, method, path string, projectUID string, body []byte) ([]byte, error) {
	tok, err := c.Token()
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, rd)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", tok)
		// No Accept header: with one, the kubeconfig asset endpoints answer in another format.
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if projectUID != "" {
			req.Header.Set("ProjectUid", projectUID)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", method, path, err)
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if rerr != nil {
			return nil, fmt.Errorf("%s %s: read response: %w", method, path, rerr)
		}
		switch {
		case resp.StatusCode == http.StatusUnauthorized && attempt == 0 && c.Renew != nil:
			ntok, err := c.Renew(ctx, tok)
			if err != nil {
				return nil, err
			}
			tok = ntok
			continue
		case resp.StatusCode == http.StatusNotFound:
			return nil, fmt.Errorf("%s %s: %w", method, path, ErrNotFound)
		case resp.StatusCode == http.StatusUnauthorized:
			return nil, fmt.Errorf("%s %s: %w: run: kubectl palette login", method, path, ErrRejected)
		case resp.StatusCode == http.StatusForbidden:
			return nil, fmt.Errorf("%s %s: %w", method, path, ErrForbidden)
		case resp.StatusCode/100 != 2:
			// The body is not echoed: it can carry request details. Only the error code is
			// read, and it is shown only when it is one of the known permission codes.
			if code := deniedCode(data); code != "" {
				return nil, fmt.Errorf("%s %s: HTTP %d %s: %w", method, path, resp.StatusCode, code, ErrForbidden)
			}
			return nil, fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)
		}
		return data, nil
	}
}

// Metadata lists every cluster the caller can see, in one unpaginated call. With no
// project scope Palette treats it as a tenant-wide request and answers 403 to a user who
// holds project-level access only.
func (c *Client) Metadata(ctx context.Context) ([]ClusterMeta, error) {
	return c.metadata(ctx, "")
}

// ProjectMetadata lists the clusters of one project.
func (c *Client) ProjectMetadata(ctx context.Context, projectUID string) ([]ClusterMeta, error) {
	return c.metadata(ctx, projectUID)
}

func (c *Client) metadata(ctx context.Context, projectUID string) ([]ClusterMeta, error) {
	b, err := c.do(ctx, http.MethodGet, "/v1/dashboard/spectroclusters/metadata", projectUID, nil)
	if err != nil {
		return nil, err
	}
	var raw struct {
		Items []struct {
			Name        string            `json:"name"`
			UID         string            `json:"uid"`
			Annotations map[string]string `json:"annotations"`
			Deletion    string            `json:"deletionTimestamp"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("parse cluster metadata: %w", err)
	}
	out := make([]ClusterMeta, 0, len(raw.Items))
	for _, i := range raw.Items {
		out = append(out, ClusterMeta{Name: i.Name, UID: i.UID, Annotations: i.Annotations, Deletion: i.Deletion})
	}
	return out, nil
}

// ProjectClusters lists the clusters of one project with the plain cluster listing
// (GET /v1/spectroclusters), 100 at a time, following listmeta.continue. Its items carry
// the same metadata fields as the dashboard listing. The listing is complete only when a
// page carries no continue token. A token seen before is an error, so a partial list is
// never returned as complete (callers prune contexts against it).
func (c *Client) ProjectClusters(ctx context.Context, projectUID string) ([]ClusterMeta, error) {
	var out []ClusterMeta
	cont := ""
	seen := map[string]bool{}
	for {
		path := "/v1/spectroclusters?limit=100"
		if cont != "" {
			path += "&continue=" + url.QueryEscape(cont)
		}
		b, err := c.do(ctx, http.MethodGet, path, projectUID, nil)
		if err != nil {
			return nil, err
		}
		var raw struct {
			Items []struct {
				Metadata struct {
					Name        string            `json:"name"`
					UID         string            `json:"uid"`
					Annotations map[string]string `json:"annotations"`
					Deletion    string            `json:"deletionTimestamp"`
				} `json:"metadata"`
			} `json:"items"`
			ListMeta struct {
				Continue string `json:"continue"`
			} `json:"listmeta"`
		}
		if err := json.Unmarshal(b, &raw); err != nil {
			return nil, fmt.Errorf("parse cluster list: %w", err)
		}
		for _, i := range raw.Items {
			m := i.Metadata
			out = append(out, ClusterMeta{Name: m.Name, UID: m.UID, Annotations: m.Annotations, Deletion: m.Deletion})
		}
		next := raw.ListMeta.Continue
		if next == "" {
			return out, nil
		}
		if seen[next] {
			return nil, fmt.Errorf("list clusters of project %s: Palette repeated a page token, the listing did not end", projectUID)
		}
		seen[next] = true
		cont = next
	}
}

// Projects lists projects so project uids can be shown as names.
func (c *Client) Projects(ctx context.Context) ([]Project, error) {
	b, err := c.do(ctx, http.MethodPost, "/v1/dashboard/projects", "", []byte("{}"))
	if err != nil {
		return nil, err
	}
	var raw struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
				UID  string `json:"uid"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("parse projects: %w", err)
	}
	out := make([]Project, 0, len(raw.Items))
	for _, i := range raw.Items {
		out = append(out, Project{UID: i.Metadata.UID, Name: i.Metadata.Name})
	}
	return out, nil
}

// KubeconfigClient fetches the OIDC kubeconfig. ErrNotFound means the cluster has no OIDC.
func (c *Client) KubeconfigClient(ctx context.Context, clusterUID, projectUID string) ([]byte, error) {
	return c.do(ctx, http.MethodGet, "/v1/spectroclusters/"+clusterUID+"/assets/kubeconfigclient", projectUID, nil)
}

// AdminKubeconfig fetches the admin kubeconfig (a static client certificate).
func (c *Client) AdminKubeconfig(ctx context.Context, clusterUID, projectUID string) ([]byte, error) {
	return c.do(ctx, http.MethodGet, "/v1/spectroclusters/"+clusterUID+"/assets/adminKubeconfig", projectUID, nil)
}
