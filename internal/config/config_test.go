package config

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"idolhub/internal/store"
)

func openConfig(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := LoadConfig(st); err != nil {
		t.Fatal(err)
	}
	return st
}

func addAccount(username string) func([]Account) ([]Account, error) {
	return func(accs []Account) ([]Account, error) {
		return append(accs, Account{Account: store.Account{Platform: "twitter", Username: username}}), nil
	}
}

// A settings save used to write back the account list it had read earlier and so deleted accounts added meanwhile.
func TestUpdateSettingsLeavesAccountsAlone(t *testing.T) {
	st := openConfig(t)
	if _, err := UpdateAccounts(st, addAccount("a")); err != nil {
		t.Fatal(err)
	}
	before, after, err := UpdateSettings(st, func(s *Settings) error { s.TwitterCookies = "new"; return nil })
	if err != nil || before.TwitterCookies != "" || after.TwitterCookies != "new" {
		t.Fatalf("before %+v, after %+v, %v", before, after, err)
	}
	if err := LoadConfig(st); err != nil {
		t.Fatal(err)
	}
	if c := GetConfig(); len(c.Accounts) != 1 || c.Cookies("twitter") != "new" {
		t.Errorf("reloaded config = %+v", c)
	}
}

func TestFailedUpdateKeepsMemory(t *testing.T) {
	st := openConfig(t)
	if _, _, err := UpdateSettings(st, func(s *Settings) error { s.QuietHours = "1-2"; return errors.New("rejected") }); err == nil {
		t.Fatal("error not returned")
	}
	_ = st.Close()
	if _, _, err := UpdateSettings(st, func(s *Settings) error { s.QuietHours = "1-2"; return nil }); err == nil {
		t.Fatal("write to a closed store succeeded")
	}
	if _, err := UpdateAccounts(st, addAccount("a")); err == nil {
		t.Fatal("write to a closed store succeeded")
	}
	if c := GetConfig(); c.QuietHours != "" || len(c.Accounts) != 0 {
		t.Errorf("config = %+v, want it unchanged", c)
	}
	if err := LoadConfig(st); err == nil {
		t.Error("an unreadable store must fail the load")
	}
}

func TestInQuietHours(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2025, 1, 1, h, 30, 0, 0, time.Local) }
	tests := []struct {
		window string
		hour   int
		want   bool
	}{
		{"", 3, false},
		{"garbage", 3, false},
		{"1-5", 3, true},
		{"1-5", 5, false},
		{"23-7", 23, true},
		{"23-7", 2, true},
		{"23-7", 12, false},
		{"8-8", 8, false},
	}
	for _, tt := range tests {
		if got := (Settings{QuietHours: tt.window}).InQuietHours(at(tt.hour)); got != tt.want {
			t.Errorf("InQuietHours(%q, %d:30) = %v, want %v", tt.window, tt.hour, got, tt.want)
		}
	}
}

func TestConcurrencyDefault(t *testing.T) {
	if got := (Settings{}).Concurrency(); got != DefaultMaxConcurrent {
		t.Errorf("default concurrency = %d", got)
	}
	if got := (Settings{MaxConcurrent: 5}).Concurrency(); got != 5 {
		t.Errorf("configured concurrency = %d", got)
	}
}
