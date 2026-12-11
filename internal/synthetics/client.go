// Copyright 2026 Cisco Systems, Inc. and its affiliates
// SPDX-License-Identifier: Apache-2.0

package synthetics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const maxAPIResponseBytes = 4 << 20

var errResultsPending = errors.New("instant-test results are pending")

type apiClient struct {
	base         *url.URL
	token        string
	aid          string
	apiCLIPath   string
	pollInterval time.Duration
}

type instantTest struct {
	resultLayer string
	resultLinks []link
	TestID      string `json:"testId"`
	Type        string `json:"type"`
	Agents      []struct {
		AgentID   string `json:"agentId"`
		AgentType string `json:"agentType"`
		AgentName string `json:"agentName"`
	} `json:"agents"`
}

type statusError struct{ code int }

func (e *statusError) Error() string { return fmt.Sprintf("ThousandEyes API returned HTTP %d", e.code) }

func newAPIClient(options Options, pollInterval time.Duration) (*apiClient, error) {
	baseURL := strings.TrimRight(options.BaseURL, "/")
	if options.BaseURL == "" {
		baseURL = "https://api.thousandeyes.com"
	}
	if !strings.HasSuffix(baseURL, "/v7") {
		baseURL += "/v7"
	}
	base, err := url.Parse(baseURL)
	if err != nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, fmt.Errorf("invalid ThousandEyes API base URL")
	}
	if base.Scheme == "http" {
		host := base.Hostname()
		ip := net.ParseIP(host)
		if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
			return nil, fmt.Errorf("ThousandEyes API base URL must use HTTPS except for localhost or a literal loopback IP")
		}
	}
	if strings.TrimSpace(options.Token) == "" {
		return nil, fmt.Errorf("a ThousandEyes API token is required")
	}
	return &apiClient{base: base, token: options.Token, aid: options.AccountGroupID, apiCLIPath: options.APICLIPath, pollInterval: pollInterval}, nil
}

func (c *apiClient) CreateInstantTest(ctx context.Context, testType string, payload []byte) (instantTest, error) {
	var layer string
	switch testType {
	case "http-server", "page-load":
		layer = testType
	case "agent-to-server":
		layer = "network"
	default:
		return instantTest{}, fmt.Errorf("unsupported instant-test type")
	}
	args := []string{"tests", testType, "instant", "--body-file", "-", "--expand", "agent"}
	var response struct {
		instantTest
		Links struct {
			TestResults []link `json:"testResults"`
		} `json:"_links"`
	}
	if err := c.callCLI(ctx, args, payload, &response, false); err != nil {
		return instantTest{}, err
	}
	instant := response.instantTest
	if !numericID.MatchString(instant.TestID) {
		return instantTest{}, fmt.Errorf("instant-test creation returned an invalid test identity")
	}
	instant.resultLayer, instant.resultLinks = layer, response.Links.TestResults
	for index := range instant.Agents {
		agent := &instant.Agents[index]
		agent.AgentName = reportText(agent.AgentName, c.token, 160)
	}
	return instant, nil
}

type resultPage struct {
	Results json.RawMessage `json:"results"`
	Test    struct {
		TestID string `json:"testId"`
	} `json:"test"`
	Links struct {
		Next link `json:"next"`
	} `json:"_links"`
}

func (c *apiClient) FetchResults(ctx context.Context, instant instantTest) ([]resultRow, error) {
	resultPath := strings.TrimRight(c.base.Path, "/") + "/test-results/" + instant.TestID + "/"
	expectedPath := resultPath + instant.resultLayer
	next, err := c.initialResultLink(instant, resultPath, expectedPath)
	if err != nil {
		return nil, err
	}
	var rows []resultRow
	visited := make(map[string]bool)
	for next != "" {
		endpoint, err := c.resultURL(next, expectedPath)
		if err != nil {
			return nil, err
		}
		key := endpoint.String()
		if visited[key] || len(visited) >= 100 {
			return nil, fmt.Errorf("invalid or excessive result pagination")
		}
		visited[key] = true
		args := []string{"test-results", instant.resultLayer, "get", "--test-id", instant.TestID}
		args, err = appendResultFilters(args, endpoint.Query())
		if err != nil {
			return nil, err
		}
		var page resultPage
		if err := c.callCLI(ctx, args, nil, &page, true); err != nil {
			var status *statusError
			if errors.As(err, &status) && status.code == http.StatusNotFound {
				return nil, errResultsPending
			}
			return nil, err
		}
		if page.Test.TestID != "" && page.Test.TestID != instant.TestID {
			return nil, fmt.Errorf("result response identifies a different test")
		}
		if len(page.Results) == 0 {
			return nil, fmt.Errorf("result response is missing its results array")
		}
		var pageRows []resultRow
		if err := json.Unmarshal(page.Results, &pageRows); err != nil {
			return nil, fmt.Errorf("invalid synthetic measurements in result response")
		}
		rows = append(rows, pageRows...)
		if len(rows) > 10000 {
			return nil, fmt.Errorf("excessive synthetic measurement count")
		}
		next = page.Links.Next.Href
	}
	return rows, nil
}

func (c *apiClient) initialResultLink(instant instantTest, resultPath, expectedPath string) (string, error) {
	endpoint := (&url.URL{Path: expectedPath}).String()
	found := len(instant.resultLinks) == 0
	for _, item := range instant.resultLinks {
		u, err := url.Parse(item.Href)
		if err != nil {
			return "", fmt.Errorf("invalid instant-test result link")
		}
		u = c.base.ResolveReference(u)
		if !strings.HasPrefix(u.Path, resultPath) {
			return "", fmt.Errorf("instant-test result link identifies a different test endpoint")
		}
		if _, err := c.resultURL(item.Href, u.Path); err != nil {
			return "", err
		}
		if u.Path == expectedPath {
			endpoint, found = item.Href, true
		}
	}
	if !found {
		return "", fmt.Errorf("instant-test creation returned no primary result endpoint")
	}
	return endpoint, nil
}

func (c *apiClient) resultURL(link, expectedPath string) (*url.URL, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, fmt.Errorf("invalid result link")
	}
	reference := *c.base
	reference.Path = expectedPath
	u = reference.ResolveReference(u)
	if u.Scheme != c.base.Scheme || !strings.EqualFold(u.Host, c.base.Host) || u.User != nil || u.Fragment != "" || u.Path != expectedPath || u.RawPath != "" {
		return nil, fmt.Errorf("unsafe result link; result links must use the configured API origin and test endpoint")
	}
	query := u.Query()
	if c.aid != "" {
		query.Set("aid", c.aid)
	}
	u.RawQuery = query.Encode()
	return u, nil
}

// Read-only requests can be retried after ambiguous failures. Both operations
// can retry an explicit rate-limit rejection.
func (c *apiClient) callCLI(ctx context.Context, args []string, payload []byte, output any, readOnly bool) error {
	args = append(args, "--http-response", "--no-redirects", "--max-response-bytes", strconv.Itoa(maxAPIResponseBytes), "--aid", c.aid)
	for attempt := 0; ; attempt++ {
		response, err := c.invoke(ctx, args, payload)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if readOnly && attempt < 2 {
				if err := waitContext(ctx, c.retryDelay(nil, attempt)); err != nil {
					return err
				}
				continue
			}
			return err
		}
		if response.StatusCode == http.StatusTooManyRequests || (readOnly && response.StatusCode >= 500 && response.StatusCode <= 599 && attempt < 2) {
			if err := waitContext(ctx, c.retryDelay(response.Headers, attempt)); err != nil {
				return err
			}
			continue
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return &statusError{code: response.StatusCode}
		}
		if err := json.Unmarshal(response.Body, output); err != nil {
			return fmt.Errorf("invalid JSON in ThousandEyes API response")
		}
		return ctx.Err()
	}
}

func appendResultFilters(args []string, query url.Values) ([]string, error) {
	delete(query, "aid")
	for _, field := range []struct{ key, flag string }{{"cursor", "cursor"}, {"direction", "direction"}, {"endDate", "end-date"}, {"expand", "expand"}, {"startDate", "start-date"}, {"window", "window"}} {
		values, ok := query[field.key]
		if !ok {
			continue
		}
		if len(values) != 1 {
			return nil, fmt.Errorf("invalid result query")
		}
		args = append(args, "--"+field.flag, values[0])
		delete(query, field.key)
	}
	if len(query) != 0 {
		return nil, fmt.Errorf("unsupported result query parameter")
	}
	return args, nil
}

type cliResponse struct {
	StatusCode int             `json:"statusCode"`
	Headers    http.Header     `json:"headers"`
	Body       json.RawMessage `json:"body"`
}

func (c *apiClient) invoke(ctx context.Context, args []string, payload []byte) (cliResponse, error) {
	binary, err := resolveAPICLIPath(c.apiCLIPath)
	if err != nil {
		return cliResponse{}, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := exec.CommandContext(requestCtx, binary, args...)
	command.WaitDelay = time.Second
	command.Stdin = bytes.NewReader(payload)
	command.Env = backendEnvironment(c.token, c.base.String())
	stdout := boundedCapture{limit: maxAPIResponseBytes + (64 << 10)}
	stderr := boundedCapture{limit: 64 << 10}
	command.Stdout, command.Stderr = &stdout, &stderr
	runErr := command.Run()
	if requestCtx.Err() != nil {
		if ctx.Err() != nil {
			return cliResponse{}, ctx.Err()
		}
		return cliResponse{}, fmt.Errorf("ThousandEyes API CLI request timed out")
	}
	if stdout.exceeded || stderr.exceeded {
		return cliResponse{}, fmt.Errorf("ThousandEyes API CLI response exceeded size limit")
	}
	var response cliResponse
	if err := json.Unmarshal(stdout.data.Bytes(), &response); err != nil || response.StatusCode < 200 || response.StatusCode > 599 || len(response.Body) == 0 || len(response.Body) > maxAPIResponseBytes {
		return cliResponse{}, fmt.Errorf("ThousandEyes API CLI did not return a valid HTTP response; verify the configured backend version")
	}
	if runErr != nil && response.StatusCode >= 200 && response.StatusCode < 300 {
		return cliResponse{}, fmt.Errorf("ThousandEyes API CLI failed while returning a successful response")
	}
	headers := make(http.Header, len(response.Headers))
	for key, values := range response.Headers {
		for _, value := range values {
			headers.Add(key, value)
		}
	}
	response.Headers = headers
	return response, nil
}

func resolveAPICLIPath(override string) (string, error) {
	if override == "" {
		override = os.Getenv("TE_API_CLI_PATH")
	}
	if override != "" {
		if path, err := exec.LookPath(override); err == nil {
			return path, nil
		}
		return "", fmt.Errorf("cannot locate the configured ThousandEyes API CLI")
	}
	name := "thousandeyes"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if executable, err := os.Executable(); err == nil {
		if path, err := exec.LookPath(filepath.Join(filepath.Dir(executable), name)); err == nil {
			return path, nil
		}
	}
	if path, err := exec.LookPath(name); err == nil {
		return path, nil
	}
	return "", fmt.Errorf("cannot locate the ThousandEyes API CLI; set --api-cli-path or TE_API_CLI_PATH")
}

func backendEnvironment(token, baseURL string) []string {
	environment := make([]string, 0, len(os.Environ())+2)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(key, "TE_TOKEN") && !strings.EqualFold(key, "TE_BASE_URL") {
			environment = append(environment, entry)
		}
	}
	return append(environment, "TE_TOKEN="+token, "TE_BASE_URL="+baseURL)
}

type boundedCapture struct {
	data     bytes.Buffer
	limit    int
	exceeded bool
}

func (capture *boundedCapture) Write(data []byte) (int, error) {
	remaining := capture.limit - capture.data.Len()
	if len(data) > remaining {
		capture.exceeded = true
		capture.data.Write(data[:max(remaining, 0)])
	} else {
		capture.data.Write(data)
	}
	return len(data), nil
}

func (c *apiClient) retryDelay(headers http.Header, attempt int) time.Duration {
	delay := c.pollInterval
	if delay > time.Second {
		delay = time.Second
	}
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	if attempt > 6 {
		attempt = 6
	}
	delay *= 1 << attempt
	if retryAfter := headers.Get("Retry-After"); retryAfter != "" {
		if seconds, err := strconv.Atoi(retryAfter); err == nil && seconds >= 0 && seconds <= 86400 {
			if candidate := time.Duration(seconds) * time.Second; candidate > delay {
				delay = candidate
			}
		} else if deadline, err := http.ParseTime(retryAfter); err == nil {
			if candidate := time.Until(deadline); candidate > delay {
				delay = candidate
			}
		}
	}
	for _, field := range []string{"X-Organization-Rate-Limit-Reset", "X-Instant-Test-Rate-Limit-Reset"} {
		if reset, err := strconv.ParseInt(headers.Get(field), 10, 64); err == nil {
			if candidate := time.Until(time.Unix(reset, 0)); candidate > delay {
				delay = candidate
			}
		}
	}
	return delay
}

func waitContext(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
