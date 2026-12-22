package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

const testServiceMap = `version: "1"
projects:
  - id: proj-test
    name: Test Platform
    namespace: test-platform:prod
    tenant: acme
    environment: prod
    services:
      - id: svc_api
        name: api
        type: gateway
        calls: [svc_db]
        tags: [public]
      - id: svc_db
        name: db
        calls: []
      - id: svc_worker
        name: worker
        type: SERVICE
        calls: [svc_db, svc_api]
`

func writeServiceMap(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "service-map.yaml")
	if err := os.WriteFile(path, []byte(testServiceMap), 0o600); err != nil {
		t.Fatalf("write service map: %v", err)
	}
	return path
}

// namespacesServer answers GET /api/v1/graphs/namespaces with the given
// status/body and counts how many times it was asked.
func namespacesServer(t *testing.T, status int, body string) (*httptest.Server, *int) {
	t.Helper()
	calls := 0
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		if r.URL.Path != "/api/v1/graphs/namespaces" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestGraphIsEmpty(t *testing.T) {
	ctx := context.Background()

	srv, _ := namespacesServer(t, http.StatusOK, `{"namespaces":[]}`)
	if empty, err := graphIsEmpty(ctx, srv.URL); err != nil || !empty {
		t.Fatalf("empty graph: got empty=%v err=%v, want true,nil", empty, err)
	}

	srv, _ = namespacesServer(t, http.StatusOK, `{"namespaces":["payments-platform:prod"]}`)
	if empty, err := graphIsEmpty(ctx, srv.URL); err != nil || empty {
		t.Fatalf("populated graph: got empty=%v err=%v, want false,nil", empty, err)
	}
}

func TestGraphIsEmptyNeverTreatsFailureAsEmpty(t *testing.T) {
	ctx := context.Background()

	// A 500 from graph-manager is "unknown", not "empty": seeding on
	// this answer would re-seed a live stack.
	srv, _ := namespacesServer(t, http.StatusInternalServerError, `boom`)
	if empty, err := graphIsEmpty(ctx, srv.URL); err == nil || empty {
		t.Fatalf("500: got empty=%v err=%v, want false,error", empty, err)
	}

	srv, _ = namespacesServer(t, http.StatusOK, `not json`)
	if empty, err := graphIsEmpty(ctx, srv.URL); err == nil || empty {
		t.Fatalf("malformed body: got empty=%v err=%v, want false,error", empty, err)
	}

	// Transport failure (graph-manager still starting) likewise.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	if empty, err := graphIsEmpty(ctx, deadURL); err == nil || empty {
		t.Fatalf("unreachable: got empty=%v err=%v, want false,error", empty, err)
	}
}

func TestBootstrapSkipsWhenGraphHasData(t *testing.T) {
	srv, calls := namespacesServer(t, http.StatusOK, `{"namespaces":["existing:prod"]}`)
	enqueued := 0
	bootstrapDemoGraphWith(context.Background(),
		func(context.Context, string) error { enqueued++; return nil },
		srv.URL, writeServiceMap(t), 0, 3)
	if enqueued != 0 {
		t.Fatalf("enqueued %d jobs over existing data, want 0", enqueued)
	}
	if *calls != 1 {
		t.Fatalf("graph-manager asked %d times, want 1 (skip immediately)", *calls)
	}
}

func TestBootstrapSeedsEmptyGraphWithExpectedPayload(t *testing.T) {
	srv, _ := namespacesServer(t, http.StatusOK, `{"namespaces":[]}`)
	mapFile := writeServiceMap(t)
	var payload string
	bootstrapDemoGraphWith(context.Background(),
		func(_ context.Context, p string) error { payload = p; return nil },
		srv.URL, mapFile, 0, 3)
	if payload == "" {
		t.Fatal("no bootstrap job enqueued for an empty graph")
	}
	var job map[string]interface{}
	if err := json.Unmarshal([]byte(payload), &job); err != nil {
		t.Fatalf("job payload is not JSON: %v", err)
	}
	if id, _ := job["job_id"].(string); len(id) <= len("bootstrap-") || id[:len("bootstrap-")] != "bootstrap-" {
		t.Fatalf("job_id: got %v, want bootstrap-<nanos>", job["job_id"])
	}
	// Empty project_id is the contract that makes processJob build
	// every project in the service map.
	if job["project_id"] != "" || job["mode"] != "service-map" {
		t.Fatalf("job: got project_id=%v mode=%v", job["project_id"], job["mode"])
	}
	sources, _ := job["sources"].(map[string]interface{})
	if sources["serviceMapFile"] != mapFile {
		t.Fatalf("sources.serviceMapFile: got %v, want %s", sources["serviceMapFile"], mapFile)
	}
}

func TestBootstrapRetriesUntilGraphManagerAnswers(t *testing.T) {
	attempts := 0
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		n := attempts
		mu.Unlock()
		if n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"namespaces":[]}`)
	}))
	defer srv.Close()

	enqueued := 0
	bootstrapDemoGraphWith(context.Background(),
		func(context.Context, string) error { enqueued++; return nil },
		srv.URL, writeServiceMap(t), time.Millisecond, 5)
	if enqueued != 1 {
		t.Fatalf("enqueued %d, want 1 after graph-manager recovered", enqueued)
	}
	if attempts != 3 {
		t.Fatalf("graph-manager asked %d times, want 3 (2 failures + success)", attempts)
	}
}

func TestBootstrapRetriesEnqueueFailureAndGivesUpBounded(t *testing.T) {
	srv, _ := namespacesServer(t, http.StatusOK, `{"namespaces":[]}`)
	calls := 0
	bootstrapDemoGraphWith(context.Background(),
		func(context.Context, string) error {
			calls++
			if calls < 3 {
				return errors.New("redis unavailable")
			}
			return nil
		}, srv.URL, writeServiceMap(t), time.Millisecond, 5)
	if calls != 3 {
		t.Fatalf("enqueue attempted %d times, want 3 (2 failures + success)", calls)
	}

	// A permanently failing enqueue must stop at maxAttempts, not spin.
	calls = 0
	bootstrapDemoGraphWith(context.Background(),
		func(context.Context, string) error { calls++; return errors.New("redis down") },
		srv.URL, writeServiceMap(t), time.Millisecond, 4)
	if calls != 4 {
		t.Fatalf("enqueue attempted %d times, want bounded 4", calls)
	}
}

func TestBootstrapSkipsWithoutServiceMap(t *testing.T) {
	srv, calls := namespacesServer(t, http.StatusOK, `{"namespaces":[]}`)
	enqueued := 0
	bootstrapDemoGraphWith(context.Background(),
		func(context.Context, string) error { enqueued++; return nil },
		srv.URL, filepath.Join(t.TempDir(), "missing.yaml"), 0, 3)
	if enqueued != 0 || *calls != 0 {
		t.Fatalf("missing map: enqueued=%d graphCalls=%d, want 0,0", enqueued, *calls)
	}
}

// fakeGraphManager records every node/edge the onboarding path writes.
type fakeGraphManager struct {
	mu        sync.Mutex
	nodes     []GraphNode
	edges     []GraphEdge
	namespace []string
	edgeCode  int
}

func (f *fakeGraphManager) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.namespace = append(f.namespace, r.URL.Query().Get("namespace"))
		switch r.URL.Path {
		case "/api/v1/graphs/nodes":
			var node GraphNode
			if err := json.Unmarshal(body, &node); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f.nodes = append(f.nodes, node)
			w.WriteHeader(http.StatusCreated)
		case "/api/v1/graphs/edges":
			var edge GraphEdge
			if err := json.Unmarshal(body, &edge); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f.edges = append(f.edges, edge)
			if f.edgeCode != 0 {
				w.WriteHeader(f.edgeCode)
				return
			}
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	})
}

// Integration: a service map on disk must land as nodes + CALLS edges
// in the graph store, in the project's namespace.
func TestServiceMapLandsInGraphStore(t *testing.T) {
	sm, err := loadServiceMap(writeServiceMap(t))
	if err != nil {
		t.Fatalf("loadServiceMap: %v", err)
	}
	if len(sm.Projects) != 1 || len(sm.Projects[0].Services) != 3 {
		t.Fatalf("parsed map: %+v", sm)
	}

	fake := &fakeGraphManager{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	if err := buildGraph(context.Background(), srv.URL, sm.Projects[0]); err != nil {
		t.Fatalf("buildGraph: %v", err)
	}
	if len(fake.nodes) != 3 {
		t.Fatalf("nodes written: got %d (%+v), want 3", len(fake.nodes), fake.nodes)
	}
	byID := map[string]GraphNode{}
	for _, n := range fake.nodes {
		byID[n.ID] = n
	}
	if byID["svc_api"].Type != "GATEWAY" {
		t.Fatalf("type must be upper-cased: %+v", byID["svc_api"])
	}
	if byID["svc_db"].Type != "SERVICE" {
		t.Fatalf("missing type must default to SERVICE: %+v", byID["svc_db"])
	}
	// api->db, worker->db, worker->api
	if len(fake.edges) != 3 {
		t.Fatalf("edges written: got %d (%+v), want 3", len(fake.edges), fake.edges)
	}
	seen := map[string]bool{}
	for _, e := range fake.edges {
		seen[e.From+"->"+e.To] = true
		if e.Type != "CALLS" || e.ID == "" {
			t.Fatalf("edge shape: %+v", e)
		}
	}
	for _, want := range []string{"svc_api->svc_db", "svc_worker->svc_db", "svc_worker->svc_api"} {
		if !seen[want] {
			t.Fatalf("missing edge %s in %v", want, seen)
		}
	}
	for _, ns := range fake.namespace {
		if ns != "test-platform:prod" {
			t.Fatalf("writes must carry the project namespace, got %q", ns)
		}
	}
}

func TestBuildGraphNodeFailureIsFatalEdgeFailureIsNot(t *testing.T) {
	sm, err := loadServiceMap(writeServiceMap(t))
	if err != nil {
		t.Fatalf("loadServiceMap: %v", err)
	}

	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	if err := buildGraph(context.Background(), deadURL, sm.Projects[0]); err == nil {
		t.Fatal("unreachable graph-manager must fail buildGraph, not report a built graph")
	}

	fake := &fakeGraphManager{edgeCode: http.StatusInternalServerError}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	if err := buildGraph(context.Background(), srv.URL, sm.Projects[0]); err != nil {
		t.Fatalf("edge failures are documented non-fatal, got %v", err)
	}
	if len(fake.nodes) != 3 {
		t.Fatalf("nodes must still land when edges fail, got %d", len(fake.nodes))
	}
}

func TestLoadServiceMapErrors(t *testing.T) {
	if _, err := loadServiceMap(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Fatal("missing file must error")
	}
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(bad, []byte("projects: [unclosed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadServiceMap(bad); err == nil {
		t.Fatal("malformed YAML must error")
	}
}
