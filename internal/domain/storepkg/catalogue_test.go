package storepkg

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeCatalogueSource struct {
	catalogue Catalogue
	err       error
}

func (f fakeCatalogueSource) Fetch(context.Context) (Catalogue, error) {
	return f.catalogue, f.err
}

type fakeFreshness struct {
	newest    time.Time
	newestErr error
	accepted  []time.Time
	acceptErr error
}

func (f *fakeFreshness) Newest(context.Context) (time.Time, error) {
	return f.newest, f.newestErr
}

func (f *fakeFreshness) Accept(_ context.Context, issuedAt time.Time) error {
	if f.acceptErr != nil {
		return f.acceptErr
	}
	f.accepted = append(f.accepted, issuedAt)
	if issuedAt.After(f.newest) {
		f.newest = issuedAt
	}
	return nil
}

// A verified catalogue is accepted only while its issue time is not older
// than the newest one accepted: an older validly signed catalogue is a
// replay, and the refusal names both times. A freshness failure fails
// closed, so a broken mark never widens what is accepted.
func TestFreshCatalogueSource(t *testing.T) {
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	jan2 := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	errUnverified := errors.New("signature does not verify")
	errMarkUnreadable := errors.New("mark unreadable")
	errDiskFull := errors.New("disk full")
	tests := []struct {
		name       string
		source     fakeCatalogueSource
		mark       fakeFreshness
		wantErr    error
		wantNewest time.Time
	}{
		{
			name:       "no mark yet accepts",
			source:     fakeCatalogueSource{catalogue: Catalogue{IssuedAt: jan1}},
			wantNewest: jan1,
		},
		{
			name:       "a newer catalogue is accepted and recorded",
			source:     fakeCatalogueSource{catalogue: Catalogue{IssuedAt: jan2}},
			mark:       fakeFreshness{newest: jan1},
			wantNewest: jan2,
		},
		{
			name:       "the same issue time is accepted again",
			source:     fakeCatalogueSource{catalogue: Catalogue{IssuedAt: jan1}},
			mark:       fakeFreshness{newest: jan1},
			wantNewest: jan1,
		},
		{
			name:    "an older catalogue is refused as a replay",
			source:  fakeCatalogueSource{catalogue: Catalogue{IssuedAt: jan1}},
			mark:    fakeFreshness{newest: jan2},
			wantErr: ErrCatalogueStale,
		},
		{
			name:    "an unverified catalogue is refused by its source",
			source:  fakeCatalogueSource{err: errUnverified},
			wantErr: errUnverified,
		},
		{
			name:    "a freshness read failure fails closed",
			source:  fakeCatalogueSource{catalogue: Catalogue{IssuedAt: jan2}},
			mark:    fakeFreshness{newestErr: errMarkUnreadable},
			wantErr: errMarkUnreadable,
		},
		{
			name:    "a freshness write failure fails closed",
			source:  fakeCatalogueSource{catalogue: Catalogue{IssuedAt: jan2}},
			mark:    fakeFreshness{acceptErr: errDiskFull},
			wantErr: errDiskFull,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := FreshCatalogueSource{Source: tt.source, Freshness: &tt.mark}
			catalogue, err := source.Fetch(t.Context())
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v; want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil {
				if catalogue.IssuedAt.IsZero() {
					t.Fatal("the accepted catalogue was not returned")
				}
				if got := tt.mark.newest; !got.Equal(tt.wantNewest) {
					t.Fatalf("mark = %s; want %s", got.Format(time.RFC3339), tt.wantNewest.Format(time.RFC3339))
				}
			}
		})
	}
}

// A catalogue without an issue time is refused: accepting one would leave
// the replay hole open for catalogues published before the field existed.
func TestCatalogueValidateRequiresIssueTime(t *testing.T) {
	entry := CatalogueEntry{Name: "github", Reference: "ghcr.io/x/github", Digest: "sha256:" + "0000000000000000000000000000000000000000000000000000000000000000"}
	tests := []struct {
		name      string
		catalogue Catalogue
		wantErr   bool
	}{
		{name: "issued and pinned", catalogue: Catalogue{IssuedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Packages: []CatalogueEntry{entry}}},
		{name: "no issue time", catalogue: Catalogue{Packages: []CatalogueEntry{entry}}, wantErr: true},
		{name: "no issue time and no packages", catalogue: Catalogue{}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.catalogue.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("err = %v; wantErr %v", err, tt.wantErr)
			}
		})
	}
}
