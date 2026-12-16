package main

import (
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
)

func TestRetryDoesNotRepeatNotFound(t *testing.T) {
	maxRetries = 3
	calls := 0
	err := retry(func() error {
		calls++
		return &azcore.ResponseError{StatusCode: http.StatusNotFound}
	})
	if !isNotFound(err) {
		t.Fatalf("expected a not found error, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 call for a 404, got %d", calls)
	}
}

func TestGetPathCycleReturnsError(t *testing.T) {
	rootFid = "root"
	dirLookup = map[string]lfsent{
		"a": {name: "a", parent: "b"},
		"b": {name: "b", parent: "a"},
	}
	if _, err := getPath("x", "a"); err == nil {
		t.Fatal("expected an error for a cyclic parent chain")
	}
}

func TestGetPathResolvesNestedDirs(t *testing.T) {
	rootFid = "root"
	dirLookup = map[string]lfsent{
		"root": {name: "", parent: ""},
		"a":    {name: "a", parent: "root"},
		"b":    {name: "b", parent: "a"},
	}
	got, err := getPath("f", "b")
	if err != nil || got != "a/b/f" {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestBlobURLKeepsSpecialCharactersInThePath(t *testing.T) {
	serviceUrl = "https://acct.blob.core.windows.net"
	containerName = "lustre"
	name := "dir with space/.::TMPNAME:D:2:28%13911#?x&y=z+é/file.txt"

	u, err := url.Parse(blobURL(name))
	if err != nil {
		t.Fatal(err)
	}
	if u.Fragment != "" || u.RawQuery != "" {
		t.Fatalf("name leaked into fragment/query: %q %q", u.Fragment, u.RawQuery)
	}
	if want := "/lustre/" + name; u.Path != want {
		t.Fatalf("got path %q, want %q", u.Path, want)
	}
}

func TestRetryRepeatsOtherErrors(t *testing.T) {
	maxRetries = 2
	calls := 0
	err := retry(func() error {
		calls++
		return errors.New("transient")
	})
	if err == nil || calls != 2 {
		t.Fatalf("expected 2 calls and an error, got %d calls, err=%v", calls, err)
	}
}
