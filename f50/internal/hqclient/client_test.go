package hqclient

import (
	"strings"
	"testing"
)

func TestBuildStableCatalogOrderIndependent(t *testing.T) {
	artists1 := []catalogArtistItem{
		{ID: "UCJrOtniJ0-NWz37R30urifQ", Name: "Alan Walker"},
		{ID: "UCsRM0YB_dabtEPGPTKo-gcw", Name: "Adele"},
		{ID: "UCqECaJ8Gagnn7YCbPEzWH6g", Name: "Taylor Swift"},
	}
	map1, contacts1 := buildStableCatalog(nil, nil, artists1, nil)
	if len(contacts1) != 3 {
		t.Fatalf("expected 3 contacts, got %d", len(contacts1))
	}

	getNum := func(name string, m map[string]catalogEntry) string {
		for num, e := range m {
			if e.Title == name {
				return num
			}
		}
		return ""
	}

	alanNum1 := getNum("Alan Walker", map1)
	adeleNum1 := getNum("Adele", map1)
	if alanNum1 == "" || adeleNum1 == "" {
		t.Fatalf("missing numbers: alan=%q adele=%q", alanNum1, adeleNum1)
	}
	if !strings.HasPrefix(alanNum1, "4") || len(alanNum1) != 7 {
		t.Fatalf("expected 7-digit 4xxxxxx number for artist, got %q", alanNum1)
	}
	if alanNum1 == adeleNum1 {
		t.Fatalf("expected distinct numbers for Alan Walker and Adele, both got %q", alanNum1)
	}

	// Now reorder artists, insert a new artist at the front, and use MPLA prefix for Alan Walker.
	artists2 := []catalogArtistItem{
		{ID: "UC0C-w0YjGpqDXGB8IHb662A", Name: "Ed Sheeran"},
		{ID: "UCsRM0YB_dabtEPGPTKo-gcw", Name: "Adele"},
		{ID: "MPLAUCJrOtniJ0-NWz37R30urifQ", Name: "Alan Walker"},
		{ID: "UCJrOtniJ0-NWz37R30urifQ", Name: "Alan Walker"}, // duplicate with non-MPLA ID
	}
	map2, contacts2 := buildStableCatalog(nil, nil, artists2, map1)
	if len(contacts2) != 3 {
		t.Fatalf("expected 3 deduplicated contacts, got %d", len(contacts2))
	}
	if got := map2[alanNum1]; got.Title != "Alan Walker" || got.ID != "UCJrOtniJ0-NWz37R30urifQ" {
		t.Fatalf("Alan Walker number %s shifted! got %+v", alanNum1, got)
	}
	if got := map2[adeleNum1]; got.Title != "Adele" {
		t.Fatalf("Adele number %s shifted! got %+v", adeleNum1, got)
	}

	// Taylor Swift was temporarily absent from artists2, but her previous number must still resolve!
	taylorNum1 := getNum("Taylor Swift", map1)
	if got := map2[taylorNum1]; got.Title != "Taylor Swift" {
		t.Fatalf("temporarily absent artist Taylor Swift lost mapping: %+v", got)
	}
}
