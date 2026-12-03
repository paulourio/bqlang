//go:build bigquery_verify

package e2e_test

// BigQuery verification: checks that the engine behaves as bqlint's rule
// pages and the catalog's typing say, run against a real project.
//
//	BQLANG_VERIFY_PROJECT=my-project go test -tags bigquery_verify -timeout 30m ./e2e/...
//
// The run creates one scratch dataset, labelled created_by=bqlang-verify
// with a one-day default table expiration, and deletes it at the end only if
// it still carries that label. Every job caps its billed bytes, the cache is
// off so bytes come from real reads, and the run stops before a job whose
// cap no longer fits in BQLANG_VERIFY_MAX_BYTES (default 20 GB).

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2/google"
)

const (
	bqvLabelKey   = "created_by"
	bqvLabelValue = "bqlang-verify"
	bqvAPI        = "https://bigquery.googleapis.com/bigquery/v2"
	// bqvMaxReply bounds one REST reply; results here are a few rows.
	bqvMaxReply = 8 << 20
	// bqvMaxRows bounds the rows read from one job.
	bqvMaxRows = 1000
	// bqvJobWait bounds the wait for one job.
	bqvJobWait = 10 * time.Minute
	mib        = int64(1) << 20
)

// bqvClient runs jobs in one project and keeps the run's billed bytes under
// a budget.
type bqvClient struct {
	http     *http.Client
	project  string
	location string
	budget   int64

	mu     sync.Mutex
	billed int64
	// reserved holds the caps of jobs still running, so concurrent jobs
	// cannot together exceed the budget.
	reserved int64
}

// bqvJob is the outcome of one job.
type bqvJob struct {
	ID        string
	Processed int64
	Billed    int64
	// Err is BigQuery's error message for a job that failed, "" otherwise.
	Err string
	// Rows holds the result rows by column name: a scalar as BigQuery's
	// string form, a repeated field as []any, a record as map[string]any.
	Rows             []map[string]any
	Schema           []bqvField
	ReferencedTables []bqvTableRef
}

type bqvTableRef struct {
	ProjectID string `json:"projectId"`
	DatasetID string `json:"datasetId"`
	TableID   string `json:"tableId"`
}

type bqvField struct {
	Name   string     `json:"name"`
	Type   string     `json:"type"`
	Mode   string     `json:"mode"`
	Fields []bqvField `json:"fields"`
}

// newBQVClient returns a client for BQLANG_VERIFY_PROJECT, or skips the test
// when it is unset.
func newBQVClient(t *testing.T) *bqvClient {
	t.Helper()

	project := os.Getenv("BQLANG_VERIFY_PROJECT")
	if project == "" {
		t.Skip("BQLANG_VERIFY_PROJECT is not set; the BigQuery verification needs a project to bill")
	}

	location := os.Getenv("BQLANG_VERIFY_LOCATION")
	if location == "" {
		location = "US"
	}

	budget := int64(20e9)
	if s := os.Getenv("BQLANG_VERIFY_MAX_BYTES"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n <= 0 {
			t.Fatalf("BQLANG_VERIFY_MAX_BYTES=%q: want a positive byte count", s)
		}

		budget = n
	}

	hc, err := google.DefaultClient(t.Context(), "https://www.googleapis.com/auth/bigquery")
	if err != nil {
		t.Fatalf("application default credentials: %v", err)
	}

	hc.Timeout = 2 * time.Minute

	return &bqvClient{http: hc, project: project, location: location, budget: budget}
}

// call sends one REST request and decodes the reply into out.
func (c *bqvClient) call(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}

		rd = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, bqvAPI+path, rd)
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, bqvMaxReply+1))
	if err != nil {
		return err
	}

	if len(data) > bqvMaxReply {
		return fmt.Errorf("%s %s: reply larger than %d bytes", method, path, bqvMaxReply)
	}

	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, bytes.TrimSpace(data))
	}

	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}

	return nil
}

// bqvRun configures one job.
type bqvRun struct {
	// Cap is the job's maximumBytesBilled. Zero means 10 MiB, the least
	// BigQuery bills a query that reads a table.
	Cap int64
	// Dry asks for a dry run, which bills nothing.
	Dry bool
	// Dataset is the default dataset for unqualified names.
	Dataset string
}

type bqvJobDoc struct {
	JobReference struct {
		JobID    string `json:"jobId"`
		Location string `json:"location"`
	} `json:"jobReference"`
	Status struct {
		State       string `json:"state"`
		ErrorResult *struct {
			Message string `json:"message"`
		} `json:"errorResult"`
	} `json:"status"`
	Statistics struct {
		TotalBytesProcessed string `json:"totalBytesProcessed"`
		Query               struct {
			TotalBytesBilled string `json:"totalBytesBilled"`
			Schema           struct {
				Fields []bqvField `json:"fields"`
			} `json:"schema"`
			ReferencedTables []bqvTableRef `json:"referencedTables"`
		} `json:"query"`
	} `json:"statistics"`
}

// query runs sql to completion and returns its outcome. A job that fails in
// BigQuery returns a bqvJob with Err set and a nil error; the error is for
// failures to run the job at all, including a cap the budget cannot cover.
func (c *bqvClient) query(ctx context.Context, sql string, o bqvRun) (*bqvJob, error) {
	limit := o.Cap
	if limit == 0 {
		limit = 10 * mib
	}

	if !o.Dry {
		if err := c.reserve(limit); err != nil {
			return nil, err
		}
		defer c.release(limit)
	}

	q := map[string]any{
		"query":              sql,
		"useLegacySql":       false,
		"useQueryCache":      false,
		"maximumBytesBilled": strconv.FormatInt(limit, 10),
	}
	if o.Dataset != "" {
		q["defaultDataset"] = map[string]string{"projectId": c.project, "datasetId": o.Dataset}
	}

	body := map[string]any{
		"jobReference":  map[string]string{"projectId": c.project, "location": c.location},
		"configuration": map[string]any{"query": q, "dryRun": o.Dry, "labels": map[string]string{bqvLabelKey: bqvLabelValue}},
	}

	var doc bqvJobDoc
	if err := c.call(ctx, http.MethodPost, "/projects/"+url.PathEscape(c.project)+"/jobs", body, &doc); err != nil {
		var msg string
		if o.Dry {
			// A dry run that does not analyze comes back as an HTTP error.
			msg = err.Error()
		}

		if msg != "" {
			return &bqvJob{Err: msg}, nil
		}

		return nil, err
	}

	deadline := time.Now().Add(bqvJobWait)
	for !o.Dry && doc.Status.State != "DONE" {
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("job %s: not done after %v", doc.JobReference.JobID, bqvJobWait)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}

		path := fmt.Sprintf("/projects/%s/jobs/%s?location=%s", url.PathEscape(c.project),
			url.PathEscape(doc.JobReference.JobID), url.QueryEscape(c.location))
		if err := c.call(ctx, http.MethodGet, path, nil, &doc); err != nil {
			return nil, err
		}
	}

	job := &bqvJob{
		ID:               doc.JobReference.JobID,
		Schema:           doc.Statistics.Query.Schema.Fields,
		ReferencedTables: doc.Statistics.Query.ReferencedTables,
	}
	job.Processed, _ = strconv.ParseInt(doc.Statistics.TotalBytesProcessed, 10, 64)
	job.Billed, _ = strconv.ParseInt(doc.Statistics.Query.TotalBytesBilled, 10, 64)

	if !o.Dry {
		c.charge(job.Billed)
	}

	if doc.Status.ErrorResult != nil {
		job.Err = doc.Status.ErrorResult.Message

		return job, nil
	}

	if !o.Dry {
		if err := c.readRows(ctx, job); err != nil {
			return nil, err
		}
	}

	return job, nil
}

func (c *bqvClient) reserve(limit int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.billed+c.reserved+limit > c.budget {
		return fmt.Errorf("budget: %d bytes billed and %d reserved; a job capped at %d would pass BQLANG_VERIFY_MAX_BYTES=%d",
			c.billed, c.reserved, limit, c.budget)
	}

	c.reserved += limit

	return nil
}

func (c *bqvClient) release(limit int64) {
	c.mu.Lock()
	c.reserved -= limit
	c.mu.Unlock()
}

func (c *bqvClient) charge(billed int64) {
	c.mu.Lock()
	c.billed += billed
	c.mu.Unlock()
}

// Billed returns the bytes billed so far.
func (c *bqvClient) Billed() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.billed
}

type bqvCell struct {
	V json.RawMessage `json:"v"`
}

type bqvRow struct {
	F []bqvCell `json:"f"`
}

// readRows reads up to bqvMaxRows result rows of a finished job.
func (c *bqvClient) readRows(ctx context.Context, job *bqvJob) error {
	var res struct {
		Schema struct {
			Fields []bqvField `json:"fields"`
		} `json:"schema"`
		Rows []bqvRow `json:"rows"`
	}

	path := fmt.Sprintf("/projects/%s/queries/%s?location=%s&maxResults=%d", url.PathEscape(c.project),
		url.PathEscape(job.ID), url.QueryEscape(c.location), bqvMaxRows)
	if err := c.call(ctx, http.MethodGet, path, nil, &res); err != nil {
		return err
	}

	job.Schema = res.Schema.Fields
	for _, r := range res.Rows {
		job.Rows = append(job.Rows, bqvRecord(res.Schema.Fields, r))
	}

	return nil
}

// bqvRecord converts one REST row into column name -> value.
func bqvRecord(fields []bqvField, r bqvRow) map[string]any {
	out := make(map[string]any, len(fields))
	for i, f := range fields {
		if i < len(r.F) {
			out[f.Name] = bqvValue(f, r.F[i].V)
		}
	}

	return out
}

func bqvValue(f bqvField, raw json.RawMessage) any {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}

	if f.Mode == "REPEATED" {
		var cells []bqvCell
		if json.Unmarshal(raw, &cells) != nil {
			return nil
		}

		elem := f
		elem.Mode = ""
		out := make([]any, len(cells))
		for i, c := range cells {
			out[i] = bqvValue(elem, c.V)
		}

		return out
	}

	if f.Type == "RECORD" || f.Type == "STRUCT" {
		var row bqvRow
		if json.Unmarshal(raw, &row) != nil {
			return nil
		}

		return bqvRecord(f.Fields, row)
	}

	var s string
	if json.Unmarshal(raw, &s) != nil {
		return string(raw)
	}

	return s
}

// bqvDataset is a scratch dataset that this run created.
type bqvDataset struct {
	ID string
}

// createScratchDataset creates a new labelled dataset with a random name.
// It never reuses an existing dataset: a name collision fails.
func (c *bqvClient) createScratchDataset(ctx context.Context, prefix string) (*bqvDataset, error) {
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return nil, err
	}

	id := prefix + "_" + hex.EncodeToString(suffix[:])
	body := map[string]any{
		"datasetReference":         map[string]string{"projectId": c.project, "datasetId": id},
		"location":                 c.location,
		"labels":                   map[string]string{bqvLabelKey: bqvLabelValue},
		"defaultTableExpirationMs": strconv.FormatInt((24 * time.Hour).Milliseconds(), 10),
		"description":              "Scratch dataset for bqlang's BigQuery verification; safe to delete.",
	}

	if err := c.call(ctx, http.MethodPost, "/projects/"+url.PathEscape(c.project)+"/datasets", body, nil); err != nil {
		return nil, err
	}

	return &bqvDataset{ID: id}, nil
}

var errNotOurs = errors.New("dataset does not carry the created_by=bqlang-verify label")

// deleteScratchDataset deletes ds with its contents, only if it still
// carries the verification label.
func (c *bqvClient) deleteScratchDataset(ctx context.Context, ds *bqvDataset) error {
	var doc struct {
		Labels map[string]string `json:"labels"`
	}

	path := "/projects/" + url.PathEscape(c.project) + "/datasets/" + url.PathEscape(ds.ID)
	if err := c.call(ctx, http.MethodGet, path, nil, &doc); err != nil {
		return err
	}

	if doc.Labels[bqvLabelKey] != bqvLabelValue {
		return fmt.Errorf("%s: %w", ds.ID, errNotOurs)
	}

	err := c.call(ctx, http.MethodDelete, path+"?deleteContents=true", nil, nil)

	return err
}

// bqvEnv is the shared state of one verification run.
type bqvEnv struct {
	c  *bqvClient
	ds *bqvDataset
}

// newBQVEnv creates the client and the scratch dataset, and deletes the
// dataset when the test ends.
func newBQVEnv(t *testing.T) *bqvEnv {
	t.Helper()

	c := newBQVClient(t)

	ds, err := c.createScratchDataset(t.Context(), "bqlang_verify")
	if err != nil {
		t.Fatalf("create scratch dataset: %v", err)
	}

	t.Logf("scratch dataset %s.%s in %s; budget %d bytes", c.project, ds.ID, c.location, c.budget)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		if err := c.deleteScratchDataset(ctx, ds); err != nil {
			t.Errorf("delete scratch dataset %s: %v", ds.ID, err)
		}

		t.Logf("billed %d bytes in all", c.Billed())
	})

	return &bqvEnv{c: c, ds: ds}
}

// table returns the qualified name of a table in the scratch dataset.
func (e *bqvEnv) table(name string) string {
	return fmt.Sprintf("`%s.%s.%s`", e.c.project, e.ds.ID, name)
}

// mustQuery runs sql and fails the test when the job cannot run or fails.
func (e *bqvEnv) mustQuery(t *testing.T, sql string, o bqvRun) *bqvJob {
	t.Helper()

	job, err := e.c.query(t.Context(), sql, o)
	if err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}

	if job.Err != "" {
		t.Fatalf("job failed: %s\n%s", job.Err, sql)
	}

	return job
}

// run runs sql and fails the test only when the job cannot run at all.
func (e *bqvEnv) run(t *testing.T, sql string, o bqvRun) *bqvJob {
	t.Helper()

	job, err := e.c.query(t.Context(), sql, o)
	if err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}

	return job
}
