//go:build (amd64 || arm64) && (linux || darwin || windows)

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"SignTools/src/config"
	"SignTools/src/library"
	"SignTools/src/vault"

	"github.com/majd/ipatool/v2/pkg/appstore"
	apphttp "github.com/majd/ipatool/v2/pkg/http"
)

type rotationApple struct {
	mu                sync.Mutex
	account           appstore.Account
	logins            int
	passwords         []string
	tokens            map[string][]string
	expired           map[string]int
	failures          map[string]string
	loginFailure      string
	postLoginError    string
	challenge         bool
	mismatch          bool
	incompleteOutput  bool
	mismatchedOutput  bool
	omitRouting       bool
	replyEmail        string
	correctStorefront bool
	loginStarted      chan struct{}
	loginRelease      <-chan struct{}
	afterLogin        func()
}

type rotationFixtureStore struct {
	*fixtureStore
	apple *rotationApple
}

func (f *rotationFixtureStore) Login(input appstore.LoginInput) (appstore.LoginOutput, error) {
	output, err := f.fixtureStore.Login(input)
	f.apple.mu.Lock()
	defer f.apple.mu.Unlock()
	if f.apple.incompleteOutput {
		output.Account.PasswordToken = ""
	}
	if f.apple.mismatchedOutput {
		output.Account.DirectoryServicesID = "999999"
	}
	return output, err
}

func (f *rotationFixtureStore) Download(input appstore.DownloadInput) (appstore.DownloadOutput, error) {
	if _, err := f.call("/download", input); err != nil {
		return appstore.DownloadOutput{}, err
	}
	return f.fixtureStore.Download(input)
}

func rotationService(t *testing.T) (*Service, *rotationApple) {
	t.Helper()
	previous := config.Current
	config.Current.File = &config.File{SaveDir: t.TempDir(), ExtraConf: config.ExtraConf{EncKey: strings.Repeat("a", 128)}}
	t.Cleanup(func() { config.Current = previous })
	apple := &rotationApple{account: appstore.Account{Email: "one@example.test", Password: accountPassword, DirectoryServicesID: "123456", StoreFront: "143441,29", Pod: "25", Name: "Synthetic Person"}, tokens: map[string][]string{}, expired: map[string]int{}, failures: map[string]string{}}
	ipa := fixtureIPA(t, "901")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apple.mu.Lock()
		output := wireResult{Apps: []appstore.App{{ID: 42, BundleID: "com.example.synthetic", Name: "Synthetic Store App", Version: "1.0"}}, Versions: []string{"901"}, Latest: "901", Version: "1.0"}
		var hold <-chan struct{}
		var started chan struct{}
		var after func()
		switch r.URL.Path {
		case "/login":
			var input appstore.LoginInput
			_ = json.NewDecoder(r.Body).Decode(&input)
			apple.logins++
			apple.passwords = append(apple.passwords, input.Password)
			output.SkipChallenge = !apple.challenge
			output.Error = apple.loginFailure
			if output.Error == "" && (!apple.challenge || input.AuthCode != "") {
				apple.account.PasswordToken = fmt.Sprintf("synthetic-rotated-token-%d", apple.logins)
				apple.account.Email = input.Email
				apple.account.Password = input.Password
				output.Account = apple.account
				if apple.replyEmail != "" {
					output.Account.Email = apple.replyEmail
				}
				if apple.omitRouting {
					output.Account.Pod, output.Account.StoreFront, output.Account.Name = "", "", ""
				}
				if apple.mismatch {
					output.Account.DirectoryServicesID = "999999"
				}
				output.PostLoginError = apple.postLoginError
			}
			hold, started, after = apple.loginRelease, apple.loginStarted, apple.afterLogin
			apple.loginRelease, apple.loginStarted, apple.afterLogin = nil, nil, nil
			http.SetCookie(w, &http.Cookie{Name: "mz_session", Value: fmt.Sprintf("synthetic-rotated-cookie-%d", apple.logins), Path: "/", HttpOnly: true})
		case "/purchase", "/purchases", "/download":
			var input struct{ Account appstore.Account }
			_ = json.NewDecoder(r.Body).Decode(&input)
			apple.tokens[r.URL.Path] = append(apple.tokens[r.URL.Path], input.Account.PasswordToken)
			if apple.expired[r.URL.Path] > 0 {
				apple.expired[r.URL.Path]--
				output.ErrorCode = "expired"
			}
			output.Error = apple.failures[r.URL.Path]
			if r.URL.Path == "/purchase" && apple.correctStorefront {
				output.Account = input.Account
				output.Account.StoreFront = "143442,29"
				output.SaveAccount = true
			}
		}
		apple.mu.Unlock()
		if started != nil {
			close(started)
		}
		if hold != nil {
			<-hold
		}
		if after != nil {
			after()
		}
		if r.URL.Path == "/ipa" {
			_, _ = w.Write(ipa)
			return
		}
		_ = json.NewEncoder(w).Encode(output)
	}))
	t.Cleanup(server.Close)
	var outputPath string
	sinfs := []appstore.Sinf{{ID: 42, Data: []byte("synthetic-license")}}
	service := &Service{factory: func(args appstore.Args) appstore.AppStore {
		executor := fixtureExecutor{client: &http.Client{Jar: args.CookieJar, Timeout: 5 * time.Second}}
		return &rotationFixtureStore{fixtureStore: &fixtureStore{args: args, client: apphttp.NewClient[wireResult](apphttp.Args{CookieJar: args.CookieJar, Executor: executor}), base: server.URL, outputPath: &outputPath, sinfs: &sinfs}, apple: apple}
	}}
	return service, apple
}

func rotationLogin(t *testing.T, service *Service) LoginResponse {
	t.Helper()
	result, err := service.Login(context.Background(), LoginRequest{ClientID: browserID, Email: "one@example.test", Password: accountPassword})
	if err != nil || result.Requires2FA || result.Session == "" {
		t.Fatalf("synthetic login failed: %v", err)
	}
	return result
}

func sealedAccount(t *testing.T, sealed string) (sessionState, appstore.Account) {
	t.Helper()
	state, err := openSession(browserID, sealed)
	if err != nil {
		t.Fatal(err)
	}
	return state, sessionAccount(state)
}

func TestRotateUsesEncryptedCredentialAndSurvivesServerRestart(t *testing.T) {
	service, apple := rotationService(t)
	login := rotationLogin(t, service)
	// A new adapter has no in-memory coordinator or account credentials.
	restarted := &Service{factory: service.factory}
	rotated, err := restarted.Rotate(context.Background(), RotateRequest{ClientID: browserID, Session: login.Session})
	if err != nil {
		t.Fatal(err)
	}
	state, account := sealedAccount(t, rotated.Session)
	if account.PasswordToken != "synthetic-rotated-token-2" || account.Password != accountPassword || account.Pod != "25" || len(state.Cookies) == 0 {
		t.Fatal("rotation lost encrypted credentials, account routing or cookies")
	}
	if rotated.Account.ID != login.Account.ID || rotated.Account.SessionID != login.Account.SessionID || rotated.Account.Revision <= login.Account.Revision {
		t.Fatal("rotation did not preserve identity and advance its revision")
	}
	encoded, _ := json.Marshal(rotated)
	if strings.Contains(string(encoded), accountPassword) || strings.Contains(string(encoded), account.PasswordToken) {
		t.Fatal("public rotation response leaked credentials")
	}
	apple.mu.Lock()
	defer apple.mu.Unlock()
	if len(apple.passwords) != 2 || apple.passwords[1] != accountPassword {
		t.Fatal("rotation did not use its sealed original credential")
	}
}

func TestPurchaseRenewsAndPreservesUpdatedStateOnLaterFailure(t *testing.T) {
	service, apple := rotationService(t)
	login := rotationLogin(t, service)
	apple.mu.Lock()
	apple.failures["/purchase"] = "synthetic license denial"
	apple.correctStorefront = true
	apple.mu.Unlock()
	result, err := service.Execute(context.Background(), "purchase", Request{ClientID: browserID, Session: login.Session, AppID: "42"})
	if err == nil || result.Session == "" || result.Account == nil {
		t.Fatal("failed purchase dropped its updated session")
	}
	_, account := sealedAccount(t, result.Session)
	if account.PasswordToken != "synthetic-rotated-token-2" || result.Account.Country != "FR" {
		t.Fatal("later failure lost token or upstream storefront correction")
	}
	apple.mu.Lock()
	defer apple.mu.Unlock()
	if apple.logins != 2 || strings.Join(apple.tokens["/purchase"], ",") != account.PasswordToken {
		t.Fatal("purchase did not use the renewed token exactly once")
	}
}

func TestFailedProactiveRenewalFallsBackWithoutRepeatedLogin(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprint(expired), func(t *testing.T) {
			service, apple := rotationService(t)
			login := rotationLogin(t, service)
			apple.mu.Lock()
			apple.loginFailure = "synthetic authentication rejection"
			if expired {
				apple.expired["/purchase"] = 1
			}
			apple.mu.Unlock()
			result, err := service.Execute(context.Background(), "purchase", Request{ClientID: browserID, Session: login.Session, AppID: "42"})
			if (err != nil) != expired || result.Session == "" {
				t.Fatal("renewal fallback did not preserve the operation result and state")
			}
			_, account := sealedAccount(t, result.Session)
			apple.mu.Lock()
			defer apple.mu.Unlock()
			if apple.logins != 2 || len(apple.tokens["/purchase"]) != 1 || apple.tokens["/purchase"][0] != account.PasswordToken {
				t.Fatal("fallback retried sign-in or used a different token")
			}
		})
	}
}

func TestExpiredReadAndDownloadRenewOnceAndPersistFailure(t *testing.T) {
	for _, operation := range []string{"purchases", "download"} {
		t.Run(operation, func(t *testing.T) {
			service, apple := rotationService(t)
			login := rotationLogin(t, service)
			apple.mu.Lock()
			apple.expired["/"+operation] = 2
			apple.mu.Unlock()
			request := Request{ClientID: browserID, Session: login.Session, AppID: "42", VersionID: "901"}
			var session string
			var err error
			if operation == "download" {
				result, callErr := service.Download(context.Background(), request, Progress{})
				session, err = result.Session, callErr
			} else {
				result, callErr := service.Execute(context.Background(), operation, request)
				session, err = result.Session, callErr
			}
			if !errors.Is(err, appstore.ErrPasswordTokenExpired) || session == "" {
				t.Fatal("expired retry lost typed failure or updated state")
			}
			_, account := sealedAccount(t, session)
			apple.mu.Lock()
			defer apple.mu.Unlock()
			if apple.logins != 2 || strings.Join(apple.tokens["/"+operation], ",") != "synthetic-rotated-token-1,synthetic-rotated-token-2" || account.PasswordToken != "synthetic-rotated-token-2" {
				t.Fatal("expired operation did not retry exactly once with its refreshed account")
			}
		})
	}
}

func TestRotationChallengeKeepsAuthenticatedSessionAndProvisioning(t *testing.T) {
	service, apple := rotationService(t)
	login := rotationLogin(t, service)
	apple.mu.Lock()
	apple.challenge = true
	apple.mu.Unlock()
	challenge, err := service.Rotate(context.Background(), RotateRequest{ClientID: browserID, Session: login.Session})
	if err != nil || !challenge.Requires2FA || challenge.Account.ID != login.Account.ID {
		t.Fatal("rotation did not return a scoped 2FA challenge")
	}
	state, old := sealedAccount(t, challenge.Session)
	if !state.Expires.After(time.Now().Add(24*time.Hour)) || state.PendingPassword != accountPassword {
		t.Fatal("2FA shortened or discarded the existing account session")
	}
	verified, err := service.Rotate(context.Background(), RotateRequest{ClientID: browserID, Session: challenge.Session, AuthCode: "123456"})
	if err != nil || verified.Requires2FA {
		t.Fatal("rotation challenge could not complete", err)
	}
	next, current := sealedAccount(t, verified.Session)
	if current.PasswordToken == old.PasswordToken || next.PendingPassword != "" || current.Pod != old.Pod {
		t.Fatal("completed rotation lost new credentials or retained pending password")
	}
}

func TestPostLoginFailureAndCancellationStillReturnRotatedState(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(fmt.Sprint(canceled), func(t *testing.T) {
			service, apple := rotationService(t)
			login := rotationLogin(t, service)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			apple.mu.Lock()
			apple.omitRouting = true
			if canceled {
				apple.afterLogin = cancel
			} else {
				apple.postLoginError = "synthetic-rotated-token-2 account=" + accountPassword
			}
			apple.mu.Unlock()
			result, err := service.Rotate(ctx, RotateRequest{ClientID: browserID, Session: login.Session})
			if err == nil || result.Session == "" {
				t.Fatal("post-login failure lost rotated state")
			}
			_, current := sealedAccount(t, result.Session)
			if current.PasswordToken != "synthetic-rotated-token-2" || current.Pod != "25" || current.StoreFront != "143441,29" || strings.Contains(err.Error(), current.PasswordToken) || strings.Contains(err.Error(), accountPassword) {
				t.Fatal("post-login failure lost or disclosed new credentials")
			}
		})
	}
}

func TestRotationRejectsAccountSubstitutionAndRedactsNewToken(t *testing.T) {
	service, apple := rotationService(t)
	login := rotationLogin(t, service)
	apple.mu.Lock()
	apple.mismatch = true
	apple.mu.Unlock()
	result, err := service.Rotate(context.Background(), RotateRequest{ClientID: browserID, Session: login.Session})
	if err == nil || result.Account.ID != login.Account.ID {
		t.Fatal("rotation substituted a different account")
	}
	_, account := sealedAccount(t, result.Session)
	if account.DirectoryServicesID != "123456" || account.PasswordToken != "synthetic-rotated-token-1" {
		t.Fatal("rotation retained mismatched credentials")
	}
}

func TestMalformedLoginOutputCannotRollBackValidRotatedKeychain(t *testing.T) {
	for _, mismatched := range []bool{false, true} {
		t.Run(fmt.Sprint(mismatched), func(t *testing.T) {
			service, apple := rotationService(t)
			login := rotationLogin(t, service)
			apple.mu.Lock()
			apple.incompleteOutput, apple.mismatchedOutput = !mismatched, mismatched
			apple.mu.Unlock()
			result, err := service.Rotate(context.Background(), RotateRequest{ClientID: browserID, Session: login.Session})
			if err == nil || result.Session == "" {
				t.Fatal("malformed Login output did not return an error with state")
			}
			_, account := sealedAccount(t, result.Session)
			if account.PasswordToken != "synthetic-rotated-token-2" || result.Account.ID != login.Account.ID {
				t.Fatal("malformed Login output rolled the valid keychain back")
			}
		})
	}
}

func TestSameAccountRotationKeepsEstablishedEmailIdentity(t *testing.T) {
	service, apple := rotationService(t)
	login := rotationLogin(t, service)
	apple.mu.Lock()
	apple.replyEmail = "canonical-alias@example.test"
	apple.mu.Unlock()
	rotated, err := service.Rotate(context.Background(), RotateRequest{ClientID: browserID, Session: login.Session})
	if err != nil || rotated.Account.ID != login.Account.ID || rotated.Account.Email != login.Account.Email {
		t.Fatal("same-DSID rotation changed the browser's account identity")
	}
	_, account := sealedAccount(t, rotated.Session)
	if account.Email != login.Account.Email || account.PasswordToken != "synthetic-rotated-token-2" {
		t.Fatal("same-DSID rotation lost the new token or established email")
	}
}

func TestQueuedOldSessionUsesCanonicalRotatedStateAndCancelableGate(t *testing.T) {
	service, apple := rotationService(t)
	login := rotationLogin(t, service)
	release, started := make(chan struct{}), make(chan struct{})
	apple.mu.Lock()
	apple.loginRelease, apple.loginStarted = release, started
	apple.mu.Unlock()
	type rotated struct {
		response LoginResponse
		err      error
	}
	rotation := make(chan rotated, 1)
	go func() {
		response, err := service.Rotate(context.Background(), RotateRequest{ClientID: browserID, Session: login.Session})
		rotation <- rotated{response, err}
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := service.Execute(ctx, "purchases", Request{ClientID: browserID, Session: login.Session}); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled waiter did not stop")
	}
	type purchased struct {
		response Response
		err      error
	}
	reads := make(chan purchased, 1)
	go func() {
		response, err := service.Execute(context.Background(), "purchases", Request{ClientID: browserID, Session: login.Session})
		reads <- purchased{response, err}
	}()
	close(release)
	newest, read := <-rotation, <-reads
	if newest.err != nil || read.err != nil || read.response.Account.Revision <= newest.response.Account.Revision {
		t.Fatal("queued requests did not advance canonical state")
	}
	apple.mu.Lock()
	defer apple.mu.Unlock()
	if strings.Join(apple.tokens["/purchases"], ",") != "synthetic-rotated-token-2" {
		t.Fatal("queued read reused the old token")
	}
}

func TestFreshLoginAndOldLineageShareCanonicalAccount(t *testing.T) {
	service, apple := rotationService(t)
	old := rotationLogin(t, service)
	// Independent prior sessions have different lineages, as can occur after
	// importing an older browser backup or restarting a server.
	other := &Service{factory: service.factory}
	newer := rotationLogin(t, other)
	newState, _ := sealedAccount(t, newer.Session)
	newState.Revision = old.Account.Revision + 10
	encoded, encodeErr := json.Marshal(newState)
	if encodeErr != nil {
		t.Fatal(encodeErr)
	}
	newer.Session, encodeErr = vault.Seal(sessionPurpose(browserID), encoded)
	if encodeErr != nil {
		t.Fatal(encodeErr)
	}
	canonical, err := service.Execute(context.Background(), "purchases", Request{ClientID: browserID, Session: newer.Session})
	if err != nil {
		t.Fatal(err)
	}
	// A fresh Login proves its own credentials under the account gate. Its
	// new lineage supersedes the canonical state, including for old jobs.
	fresh := rotationLogin(t, service)
	result, err := service.Execute(context.Background(), "purchases", Request{ClientID: browserID, Session: old.Session})
	if err != nil || result.Account.SessionID != fresh.Account.SessionID || result.Account.Revision <= fresh.Account.Revision || fresh.Account.Revision <= canonical.Account.Revision {
		t.Fatal("old lineage escaped the account coordinator")
	}
	_, current := sealedAccount(t, result.Session)
	apple.mu.Lock()
	defer apple.mu.Unlock()
	if apple.tokens["/purchases"][len(apple.tokens["/purchases"])-1] != current.PasswordToken || current.PasswordToken != "synthetic-rotated-token-3" {
		t.Fatal("fresh login and queued old job branched account tokens")
	}
}

func TestFailedDownloadAfterRenewalLeavesNoLibraryArtifact(t *testing.T) {
	service, apple := rotationService(t)
	login := rotationLogin(t, service)
	apple.mu.Lock()
	apple.expired["/download"] = 1
	apple.mu.Unlock()
	service.importArtifact = func(_ io.Reader, _, _, _ string) (library.Artifact, error) {
		return library.Artifact{}, errors.New("synthetic import failure")
	}
	result, err := service.Download(context.Background(), Request{ClientID: browserID, Session: login.Session, AppID: "42", VersionID: "901"}, Progress{})
	if err == nil || result.Session == "" || result.Artifact.ID != "" {
		t.Fatal("failed import did not preserve only the account update")
	}
	_, account := sealedAccount(t, result.Session)
	artifacts, listErr := library.List()
	if listErr != nil || len(artifacts) != 0 || account.PasswordToken != "synthetic-rotated-token-2" {
		t.Fatal("failed download lost its refreshed account or left an orphaned artifact")
	}
}

func TestFreshLoginFailureCannotReadCanonicalAccount(t *testing.T) {
	service, apple := rotationService(t)
	login := rotationLogin(t, service)
	apple.mu.Lock()
	apple.loginFailure = "synthetic wrong password"
	apple.mu.Unlock()
	failed, err := service.Login(context.Background(), LoginRequest{ClientID: browserID, Email: login.Account.Email, Password: "synthetic-wrong-password"})
	if err == nil || failed.Session != "" || failed.Account.ID != "" {
		t.Fatal("a fresh failed login inherited a cached authenticated account")
	}
	state, account := sealedAccount(t, login.Session)
	read, err := service.Execute(context.Background(), "purchases", Request{ClientID: browserID, Session: login.Session})
	if err != nil || read.Account.ID != login.Account.ID || read.Account.Revision <= state.Revision {
		t.Fatal("failed fresh login damaged the authenticated canonical account")
	}
	_, current := sealedAccount(t, read.Session)
	if current.PasswordToken != account.PasswordToken {
		t.Fatal("failed fresh login replaced the authenticated credential")
	}
}
