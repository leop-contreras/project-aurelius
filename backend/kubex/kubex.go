package kubex

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	Image         = "hashicorp/http-echo"
	Tag           = "latest"
	ContainerPort = 5678
	Label         = "aurelius.instance"
	Timeout       = 30 * time.Second
	apiServer     = "https://kubernetes.default.svc"
	accountDir    = "/var/run/secrets/kubernetes.io/serviceaccount/"
)

type Client struct {
	http      *http.Client
	namespace string
}

func NewClient() *Client {
	pool := x509.NewCertPool()
	if ca, err := os.ReadFile(accountDir + "ca.crt"); err == nil {
		pool.AppendCertsFromPEM(ca)
	}

	namespace, _ := os.ReadFile(accountDir + "namespace")

	return &Client{
		http: &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: pool},
			},
		},
		namespace: strings.TrimSpace(string(namespace)),
	}
}

func Name(id int) string {
	return fmt.Sprintf("aurelius-instance-%d", id)
}

func (c *Client) path(kind string) string {
	return "/api/v1/namespaces/" + c.namespace + "/" + kind
}

func (c *Client) do(method string, path string, body any) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(payload)
	}

	token, err := os.ReadFile(accountDir + "token")
	if err != nil {
		return 0, nil, err
	}

	req, err := http.NewRequest(method, apiServer+path, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()

	data, err := io.ReadAll(res.Body)
	return res.StatusCode, data, err
}

func (c *Client) RunInstance(id int, name string, port int) error {
	labels := map[string]string{Label: strconv.Itoa(id)}

	pod := map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]any{"name": Name(id), "labels": labels},
		"spec": map[string]any{
			"containers": []map[string]any{{
				"name":            "http-echo",
				"image":           Image + ":" + Tag,
				"args":            []string{"-text=Hello from " + name},
				"ports":           []map[string]int{{"containerPort": ContainerPort}},
				"imagePullPolicy": "IfNotPresent",
			}},
		},
	}

	code, data, err := c.do("POST", c.path("pods"), pod)
	if err != nil {
		return err
	}
	if code != http.StatusCreated {
		return fmt.Errorf("create pod %s: %d %s", Name(id), code, data)
	}

	service := map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   map[string]any{"name": Name(id), "labels": labels},
		"spec": map[string]any{
			"type":     "LoadBalancer",
			"selector": labels,
			"ports":    []map[string]int{{"port": port, "targetPort": ContainerPort, "nodePort": port}},
		},
	}

	code, data, err = c.do("POST", c.path("services"), service)
	if err != nil {
		return err
	}
	if code != http.StatusCreated {
		return fmt.Errorf("create service %s: %d %s", Name(id), code, data)
	}

	deadline := time.Now().Add(Timeout)
	for time.Now().Before(deadline) {
		code, data, err = c.do("GET", c.path("pods")+"/"+Name(id), nil)
		if err != nil {
			return err
		}
		if code != http.StatusOK {
			return fmt.Errorf("get pod %s: %d %s", Name(id), code, data)
		}

		var status struct {
			Status struct {
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		}
		if err := json.Unmarshal(data, &status); err != nil {
			return err
		}
		for _, condition := range status.Status.Conditions {
			if condition.Type == "Ready" && condition.Status == "True" {
				return nil
			}
		}

		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("wait pod %s: not ready after %s", Name(id), Timeout)
}

func (c *Client) RemoveInstance(id int) error {
	code, data, err := c.do("DELETE", c.path("services")+"/"+Name(id), nil)
	if err != nil {
		return err
	}
	if code != http.StatusOK && code != http.StatusAccepted && code != http.StatusNotFound {
		return fmt.Errorf("delete service %s: %d %s", Name(id), code, data)
	}

	code, data, err = c.do("DELETE", c.path("pods")+"/"+Name(id)+"?gracePeriodSeconds=5", nil)
	if err != nil {
		return err
	}
	if code != http.StatusOK && code != http.StatusAccepted && code != http.StatusNotFound {
		return fmt.Errorf("delete pod %s: %d %s", Name(id), code, data)
	}
	return nil
}
