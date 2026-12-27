package artistgrid

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/githubesson/lumen/internal/testdb"
)

func TestScanPinReportsHistoryFailure(t *testing.T) {
	ctx, pool := testdb.Open(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"eras":{"era":{"data":{"music":[{"urls":["https://music.froste.lol/a","https://music.froste.lol/b"]}]}}}}`)
	}))
	defer srv.Close()
	store := NewStore(testdb.FailOnce(t, pool, "INSERT INTO artistgrid_downloads"))
	pin, err := store.AddPin(ctx, AddPinInput{RootPath: t.TempDir(), TrackerID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.DeletePin(ctx, pin.ID) })
	scanner := &Scanner{Store: store, Client: &Client{HTTP: srv.Client(), TrackerAPI: srv.URL + "/"}}
	summary, scanErr := scanner.ScanPin(ctx, pin)
	if scanErr == nil || summary.Skipped != 2 {
		t.Fatalf("scan = %+v, err = %v", summary, scanErr)
	}
	saved, err := store.GetPin(ctx, pin.ID)
	if err != nil || saved.LastSuccessAt != nil || saved.LastError != scanErr.Error() {
		t.Fatalf("scan status = %+v, err = %v", saved, err)
	}
	rows, err := store.ListDownloads(ctx, pin.ID, 10)
	if err != nil || len(rows) != 1 || rows[0].SourceURL != "https://music.froste.lol/b" {
		t.Fatalf("remaining history = %+v, err = %v", rows, err)
	}
}
