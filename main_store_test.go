package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"SignTools/src/library"
	"SignTools/src/store"
	"SignTools/src/tasks"

	"github.com/labstack/echo/v4"
)

type testStoreAPI struct{ calls []string }

func (s *testStoreAPI) Login(context.Context, store.LoginRequest) (store.LoginResponse, error) {
	s.calls = append(s.calls, "login")
	return store.LoginResponse{Session: "sealed-fixture", Requires2FA: true}, nil
}
func (s *testStoreAPI) Rotate(context.Context, store.RotateRequest) (store.LoginResponse, error) {
	s.calls = append(s.calls, "rotate")
	return store.LoginResponse{Session: "sealed-fixture", Requires2FA: true}, nil
}
func (s *testStoreAPI) Execute(_ context.Context, operation string, _ store.Request) (store.Response, error) {
	s.calls = append(s.calls, operation)
	return store.Response{Session: "sealed-fixture"}, nil
}
func (s *testStoreAPI) Download(context.Context, store.Request, store.Progress) (store.DownloadResult, error) {
	return store.DownloadResult{Session: "sealed-fixture"}, nil
}
func storeTestRouter(t *testing.T) (*echo.Echo, *testStoreAPI) {
	t.Helper()
	api := &testStoreAPI{}
	previous := store.Default
	store.Default = api
	t.Cleanup(func() { store.Default = previous })
	e := echo.New()
	registerStoreRoutes(e, func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if c.Request().Header.Get("Authorization") != "fixture" {
				return echo.ErrUnauthorized
			}
			return next(c)
		}
	})
	return e, api
}
func TestStoreRoutesRequireAuthenticationAndOrigin(t *testing.T) {
	e, api := storeTestRouter(t)
	for _, path := range []string{"info", "countries", "login", "rotate", "search", "purchases", "purchase", "versions", "version-metadata", "version-metadata-batch", "repair", "download"} {
		method := http.MethodPost
		if path == "info" || path == "countries" {
			method = http.MethodGet
		}
		request := httptest.NewRequest(method, "https://signtools.test/api/store/"+path, strings.NewReader(`{"clientId":"browser_fixture_123456","session":"sealed-fixture"}`))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s returned %d", path, recorder.Code)
		}
		if method == http.MethodGet {
			continue
		}
		request = httptest.NewRequest(method, "https://signtools.test/api/store/"+path, strings.NewReader(`{}`))
		request.Header.Set("Authorization", "fixture")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", "https://attacker.test")
		recorder = httptest.NewRecorder()
		e.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusForbidden {
			t.Fatalf("cross-origin %s returned %d", path, recorder.Code)
		}
	}
	if len(api.calls) != 0 {
		t.Fatal("rejected route invoked App Store")
	}
}
func TestStoreRoutesDispatchExactOperationsAndTwoFactorChallenge(t *testing.T) {
	e, api := storeTestRouter(t)
	for _, operation := range []string{"login", "rotate", "search", "purchases", "purchase", "versions", "version-metadata", "version-metadata-batch"} {
		request := httptest.NewRequest(http.MethodPost, "https://signtools.test/api/store/"+operation, strings.NewReader(`{"clientId":"browser_fixture_123456","session":"sealed-fixture"}`))
		request.Header.Set("Authorization", "fixture")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", "https://signtools.test")
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s returned %d: %s", operation, recorder.Code, recorder.Body.String())
		}
		if recorder.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("session response was cacheable")
		}
		if (operation == "login" || operation == "rotate") && !strings.Contains(recorder.Body.String(), `"requires2FA":true`) {
			t.Fatal("2FA challenge was hidden")
		}
	}
	if strings.Join(api.calls, ",") != "login,rotate,search,purchases,purchase,versions,version-metadata,version-metadata-batch" {
		t.Fatalf("operation dispatch changed: %v", api.calls)
	}
}
func TestStoreDownloadReturnsBackgroundTaskWithoutCredentials(t *testing.T) {
	e, _ := storeTestRouter(t)
	previous := tasks.Default
	tasks.Default = tasks.New(1)
	t.Cleanup(func() { tasks.Default = previous })
	request := httptest.NewRequest(http.MethodPost, "https://signtools.test/api/store/download", strings.NewReader(`{"clientId":"browser_fixture_123456","session":"sealed-fixture","displayName":"private-name"}`))
	request.Header.Set("Authorization", "fixture")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://signtools.test")
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("download returned %d: %s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "sealed-fixture") || strings.Contains(recorder.Body.String(), "private-name") {
		t.Fatal("download request secrets leaked into task creation response")
	}
	var task tasks.Task
	if err := json.Unmarshal(recorder.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		current, ok := tasks.Default.Get("browser_fixture_123456", task.ID)
		if ok && current.State == "succeeded" {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("download task did not finish")
}

type repairStoreAPI struct {
	testStoreAPI
	calls chan int
}

func (s *repairStoreAPI) Repair(_ context.Context, request store.RepairRequest, _ store.Progress) (store.DownloadResult, error) {
	s.calls <- len(request.Sessions)
	return store.DownloadResult{Session: "sealed-repaired-fixture"}, nil
}
func TestStoreRepairValidatesPoolBeforeQueueAndUsesScopedBodyLimit(t *testing.T) {
	e, _ := storeTestRouter(t)
	api := &repairStoreAPI{calls: make(chan int, 4)}
	store.Default = api
	previous := tasks.Default
	tasks.Default = tasks.New(1)
	t.Cleanup(func() { tasks.Default = previous })
	send := func(path string, sessions []string) *httptest.ResponseRecorder {
		data, err := json.Marshal(store.RepairRequest{ClientID: "browser_fixture_123456", ArtifactID: "fixture-artifact", Sessions: sessions})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "https://signtools.test/api/store/"+path, bytes.NewReader(data))
		request.Header.Set("Authorization", "fixture")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", "https://signtools.test")
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, request)
		return recorder
	}
	valid := make([]string, 32)
	for index := range valid {
		valid[index] = strings.Repeat("x", 192<<10)
	}
	response := send("repair", valid)
	if response.Code != http.StatusAccepted {
		t.Fatalf("valid 32-account pool above ordinary 5MiB limit failed: %d %s", response.Code, response.Body.String())
	}
	select {
	case count := <-api.calls:
		if count != 32 {
			t.Fatal("repair pool was truncated")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("valid repair did not run")
	}
	var started tasks.Task
	if err := json.Unmarshal(response.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		current, _ := tasks.Default.Get("browser_fixture_123456", started.ID)
		if current.State == "succeeded" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if ordinary := send("search", valid); ordinary.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("ordinary store body limit was enlarged: %d", ordinary.Code)
	}
	for _, test := range []struct {
		name     string
		sessions []string
		status   int
	}{
		{"too-many", make([]string, 33), http.StatusBadRequest},
		{"one-too-large", []string{strings.Repeat("x", (4<<20)+1)}, http.StatusRequestEntityTooLarge},
		{"total-too-large", []string{strings.Repeat("x", 4<<20), strings.Repeat("x", 4<<20), strings.Repeat("x", 4<<20), strings.Repeat("x", 4<<20), strings.Repeat("x", 4<<20), strings.Repeat("x", 4<<20), strings.Repeat("x", 4<<20), strings.Repeat("x", 4<<20), "x"}, http.StatusRequestEntityTooLarge},
	} {
		before := len(tasks.Default.List("browser_fixture_123456"))
		response := send("repair", test.sessions)
		if response.Code != test.status {
			t.Fatalf("%s returned %d: %s", test.name, response.Code, response.Body.String())
		}
		if len(tasks.Default.List("browser_fixture_123456")) != before {
			t.Fatalf("%s was queued before validation", test.name)
		}
	}
	select {
	case <-api.calls:
		t.Fatal("invalid repair reached adapter")
	default:
	}
}
func TestStoreDecoderReports413ForKnownAndStreamedOversizeBodies(t *testing.T) {
	for _, body := range []string{`{"session":"` + strings.Repeat("x", 100) + `"}`, `{}` + strings.Repeat(" ", 100)} {
		for _, knownLength := range []bool{true, false} {
			e := echo.New()
			request := httptest.NewRequest(http.MethodPost, "https://signtools.test/api/store/repair", strings.NewReader(body))
			if !knownLength {
				request.ContentLength = -1
			}
			recorder := httptest.NewRecorder()
			context := e.NewContext(request, recorder)
			var value any
			err := storeJSONLimit(context, &value, 64)
			var httpErr *echo.HTTPError
			if !errors.As(err, &httpErr) || httpErr.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("oversize JSON did not return 413: %v", err)
			}
		}
	}
}

type failedStoreAPI struct {
	testStoreAPI
	canceled bool
}

func failedStoreAccount() store.Account {
	return store.Account{ID: "synthetic-account", Email: "one@example.test", Country: "FR", SessionID: "synthetic-session-lineage", Revision: 1800000000000}
}
func (*failedStoreAPI) Login(context.Context, store.LoginRequest) (store.LoginResponse, error) {
	return store.LoginResponse{Session: "sealed-updated-fixture", Account: failedStoreAccount()}, errors.New("Synthetic login failure")
}
func (*failedStoreAPI) Rotate(context.Context, store.RotateRequest) (store.LoginResponse, error) {
	return store.LoginResponse{Session: "sealed-updated-fixture", Account: failedStoreAccount()}, errors.New("Synthetic rotation failure")
}
func (*failedStoreAPI) Execute(context.Context, string, store.Request) (store.Response, error) {
	account := failedStoreAccount()
	return store.Response{Session: "sealed-updated-fixture", Account: &account}, errors.New("Synthetic operation failure")
}
func (s *failedStoreAPI) Download(context.Context, store.Request, store.Progress) (store.DownloadResult, error) {
	result := store.DownloadResult{Session: "sealed-updated-fixture", Account: failedStoreAccount(), Artifact: library.Artifact{ID: "rejected-artifact"}}
	if s.canceled {
		return result, context.Canceled
	}
	return result, errors.New("Synthetic download failure")
}
func (s *failedStoreAPI) Repair(ctx context.Context, _ store.RepairRequest, progress store.Progress) (store.DownloadResult, error) {
	return s.Download(ctx, store.Request{}, progress)
}

func TestStoreFailuresReturnAccountUpdatesInTheStandardEnvelope(t *testing.T) {
	e, _ := storeTestRouter(t)
	store.Default = &failedStoreAPI{}
	for _, path := range []string{"login", "rotate", "purchase"} {
		request := httptest.NewRequest(http.MethodPost, "https://signtools.test/api/store/"+path, strings.NewReader(`{"clientId":"browser_fixture_123456","session":"sealed-fixture"}`))
		request.Header.Set("Authorization", "fixture")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", "https://signtools.test")
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, request)
		var response struct {
			Message string        `json:"message"`
			Session string        `json:"session"`
			Account store.Account `json:"account"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if recorder.Code != http.StatusBadRequest || response.Message == "" || response.Session != "sealed-updated-fixture" || response.Account.Revision != failedStoreAccount().Revision || recorder.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s dropped its account update: %d %s", path, recorder.Code, recorder.Body.String())
		}
	}
}

func TestFailedAndCanceledStoreTasksRetainOnlyAccountRecovery(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		for _, path := range []string{"download", "repair"} {
			t.Run(path+fmt.Sprint(canceled), func(t *testing.T) {
				e, _ := storeTestRouter(t)
				store.Default = &failedStoreAPI{canceled: canceled}
				previous := tasks.Default
				manager := tasks.New(1)
				tasks.Default = manager
				t.Cleanup(func() { tasks.Default = previous })
				request := httptest.NewRequest(http.MethodPost, "https://signtools.test/api/store/"+path, strings.NewReader(`{"clientId":"browser_fixture_123456","session":"sealed-fixture","sessions":["sealed-fixture"],"artifactId":"synthetic-artifact"}`))
				request.Header.Set("Authorization", "fixture")
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Origin", "https://signtools.test")
				recorder := httptest.NewRecorder()
				e.ServeHTTP(recorder, request)
				if recorder.Code != http.StatusAccepted {
					t.Fatalf("task failed to queue: %s", recorder.Body.String())
				}
				var created tasks.Task
				if err := json.Unmarshal(recorder.Body.Bytes(), &created); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					current, _ := manager.Get("browser_fixture_123456", created.ID)
					if current.State == "failed" || current.State == "cancelled" {
						encoded, err := json.Marshal(current.Result)
						if err != nil {
							t.Fatal(err)
						}
						if !strings.Contains(string(encoded), "sealed-updated-fixture") || !strings.Contains(string(encoded), "synthetic-account") || strings.Contains(string(encoded), "rejected-artifact") || strings.Contains(string(encoded), `"artifact"`) {
							t.Fatalf("unsafe or missing task recovery: %s", encoded)
						}
						return
					}
					time.Sleep(time.Millisecond)
				}
				t.Fatal("synthetic failed task did not finish")
			})
		}
	}
}
