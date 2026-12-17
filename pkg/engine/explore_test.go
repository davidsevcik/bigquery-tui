package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/davidsevcik/bigquery-tui/pkg/api"
	"github.com/davidsevcik/bigquery-tui/pkg/bq"
	"github.com/davidsevcik/bigquery-tui/pkg/bq/bqtest"
	"github.com/davidsevcik/bigquery-tui/pkg/export"
	"github.com/davidsevcik/bigquery-tui/pkg/format"
	"github.com/davidsevcik/bigquery-tui/pkg/handoff"
	"github.com/davidsevcik/bigquery-tui/pkg/runs"
)

func (e *env) openWithTables() *Engine {
	e.t.Helper()
	eng, err := Open(ctx, Options{
		Config:  e.cfg,
		Meta:    func(context.Context) (bq.Metadata, error) { return e.fake, nil },
		Tables:  func(context.Context) (bq.Tables, error) { return e.fake, nil },
		Jobs:    func(context.Context) (bq.Jobs, error) { return e.fake, nil },
		Now:     func() time.Time { return e.now },
		Backoff: func(int) time.Duration { return 0 },
	})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { eng.Close() })
	return eng
}

func synced(t *testing.T, selected ...string) (*env, *Engine) {
	t.Helper()
	e := newEnv(t, selected...)
	view := bqtest.Table("v_orders")
	view.Type, view.ViewSQL = api.TypeView, "SELECT * FROM orders"
	e.fake.Projects["proj-a"].Datasets[0].Tables = append(e.fake.Projects["proj-a"].Datasets[0].Tables, view,
		bqtest.Table("events_20240101", "u"), bqtest.Table("events_20240102", "u"))
	e.fake.TableData = map[string]bqtest.TableData{
		"proj-a.sales.orders": {
			Info: bq.TableInfo{Type: api.TypeTable, Bytes: 4096, Schema: []bq.Field{{Name: "id", Type: "INTEGER"}, {Name: "amount", Type: "STRING"}}},
			Rows: [][]any{{"1", "ten"}, {"2", nil}, {"3", "a very long value indeed"}},
		},
	}
	eng := e.openWithTables()
	h, err := eng.StartSync(ctx, api.SyncScope{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReloadIndex(ctx); err != nil {
		t.Fatal(err)
	}
	return e, eng
}

func TestSearchAndBrowseAfterSync(t *testing.T) {
	_, eng := synced(t, "proj-a", "proj-b", "proj-never")
	e2 := eng
	r, err := e2.Search(ctx, "orders", api.SearchOptions{TablesOnly: true})
	if err != nil || len(r.Results) != 2 || r.Results[0].Path.String() != "proj-a.sales.orders" {
		t.Fatalf("%+v %v", r.Results, err)
	}
	r, _ = e2.Search(ctx, "col:amount", api.SearchOptions{})
	if len(r.Results) != 1 || r.Results[0].ColumnHits[0].FieldPath != "amount" {
		t.Fatalf("%+v", r.Results)
	}
	ps := e2.Projects()
	if len(ps) != 3 || ps[2].Name != "proj-never" {
		t.Fatalf("%+v", ps)
	}
	if ps[2].UnitStatus != api.UnitInaccessible || ps[2].Error == "" || !ps[2].Stale {
		t.Fatalf("unsynced project carries its discovery error: %+v", ps[2])
	}
	if ds := e2.Datasets("proj-a"); len(ds) != 2 || ds[0].Name != "sales" || ds[0].Children != 4 {
		t.Fatalf("%+v", ds)
	}
	ts := e2.Tables("proj-a", "sales")
	if len(ts) != 3 || ts[0].Kind != api.KindShards || ts[0].Children != 2 {
		t.Fatalf("shards collapse in browse: %+v", ts)
	}
	if m := e2.ShardMembers("proj-a", "sales", "events_YYYYMMDD", ""); len(m) != 2 {
		t.Fatalf("%+v", m)
	}
}

func TestSearchDatasetDescriptionWithoutRegionViews(t *testing.T) {
	e := newEnv(t, "proj-a")
	e.fake.Projects["proj-a"].Datasets[0].Meta.Description = "granted to bqt-restricted"
	e.fake.Fail(bqtest.Failure{Method: "RegionTables", Err: bqtest.PermissionError("region views")})
	eng := e.open(false)
	h, err := eng.StartSync(ctx, api.SyncScope{})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := h.Wait(); err != nil || res.UnitsOK != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	if err := eng.ReloadIndex(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := eng.Search(ctx, "desc:restricted", api.SearchOptions{})
	if err != nil || len(r.Results) != 1 || r.Results[0].Path.String() != "proj-a.sales.orders" {
		t.Fatalf("desc: must match the dataset description from datasets.get: %+v %v", r.Results, err)
	}
}

func TestTableDetailStatsAndPreview(t *testing.T) {
	e, eng := synced(t, "proj-a")
	p := api.ObjectPath{Project: "proj-a", Dataset: "sales", Table: "orders"}
	d, err := eng.TableDetail(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if d.Location != "EU" || len(d.Table.Columns) != 2 || d.Status != api.UnitOK || d.Stale || d.SyncedAt == nil {
		t.Fatalf("%+v", d)
	}
	v, _ := eng.TableDetail(ctx, api.ObjectPath{Project: "proj-a", Dataset: "sales", Table: "v_orders"})
	if v.Table.ViewSQL != "SELECT * FROM orders" || v.Table.Type != api.TypeView {
		t.Fatalf("%+v", v.Table)
	}
	if _, err := eng.TableDetail(ctx, api.ObjectPath{Project: "x", Dataset: "y", Table: "z"}); !errors.Is(err, ErrUnknownTable) {
		t.Fatalf("%v", err)
	}

	st, err := eng.TableStats(ctx, p)
	if err != nil || st.Rows != 3 || st.Bytes != 4096 {
		t.Fatalf("%+v %v", st, err)
	}
	if _, err := eng.TableStats(ctx, p); err != nil {
		t.Fatal(err)
	}
	if n := len(e.fake.CallsTo("GetTable")); n != 1 {
		t.Fatalf("stats are cached, got %d calls", n)
	}

	page, err := eng.Preview(ctx, p, 0, 2, format.Options{MaxChars: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.TotalRows != 3 || len(page.Rows) != 2 || page.Columns[0].Name != "id" || page.Rows[0][0].Text != "1" || !page.Rows[1][1].Null {
		t.Fatalf("%+v", page)
	}
	page, _ = eng.Preview(ctx, p, 2, 20, format.Options{MaxChars: 10})
	if len(page.Rows) != 1 || page.StartIndex != 2 || !page.Rows[0][1].Truncated || page.Rows[0][1].Text != "a very lon" {
		t.Fatalf("paging and truncation: %+v", page)
	}
	if _, err := eng.Preview(ctx, api.ObjectPath{Project: "proj-a", Dataset: "sales", Table: "v_orders"}, 0, 5, format.Options{}); !errors.Is(err, bq.ErrNeedsQuery) {
		t.Fatalf("views need a query: %v", err)
	}
}

func TestPreviewOfAMaterializedViewNeedsAQuery(t *testing.T) {
	e := newEnv(t, "proj-a")
	mv := bqtest.Table("mv_totals", "n")
	mv.Type = api.TypeMView
	ds := &e.fake.Projects["proj-a"].Datasets[0]
	ds.Tables = append(ds.Tables, mv)
	e.fake.TableData = map[string]bqtest.TableData{
		"proj-a.sales.orders": {Info: bq.TableInfo{Type: api.TypeMView, Schema: []bq.Field{{Name: "id", Type: "INTEGER"}}}},
	}
	eng := e.openWithTables()
	h, err := eng.StartSync(ctx, api.SyncScope{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReloadIndex(ctx); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"mv_totals", "orders"} {
		p := api.ObjectPath{Project: "proj-a", Dataset: "sales", Table: table}
		if _, err := eng.Preview(ctx, p, 0, 5, format.Options{}); !errors.Is(err, bq.ErrNeedsQuery) {
			t.Fatalf("%s: materialized views need a query: %v", table, err)
		}
	}
	if n := len(e.fake.CallsTo("ListRows")); n != 0 {
		t.Fatalf("tabledata.list called %d times", n)
	}
}

func TestPreviewFormatsCellsLikeARun(t *testing.T) {
	e, eng := synced(t, "proj-a")
	e.fake.TableData["proj-a.sales.orders"] = bqtest.TableData{
		Info: bq.TableInfo{Type: api.TypeTable, Schema: []bq.Field{{Name: "note", Type: "STRING"}, {Name: "tags", Type: "STRING", Mode: "REPEATED"}}},
		Rows: [][]any{{"one\ntwo", []any{map[string]any{"v": "a"}, map[string]any{"v": "b"}}}},
	}
	p := api.ObjectPath{Project: "proj-a", Dataset: "sales", Table: "orders"}
	grid, err := eng.Preview(ctx, p, 0, 1, format.Options{MaxChars: 200, ArraySummary: true})
	if err != nil {
		t.Fatal(err)
	}
	full, err := eng.Preview(ctx, p, 0, 1, format.Options{MaxChars: 1 << 20, KeepNewlines: true})
	if err != nil {
		t.Fatal(err)
	}
	if g, f := grid.Rows[0], full.Rows[0]; strings.Contains(g[0].Text, "\n") || f[0].Text != "one\ntwo" || g[1].Text == f[1].Text {
		t.Fatalf("the options reach the cells: grid %+v, record %+v", g, f)
	}
}

func TestPreviewRawGivesTheNestedSchemaAndTheRowsUnformatted(t *testing.T) {
	e, eng := synced(t, "proj-a")
	schema := []bq.Field{
		{Name: "id", Type: "INTEGER"},
		{Name: "customer", Type: "RECORD", Fields: []bq.Field{
			{Name: "name", Type: "STRING"},
			{Name: "home", Type: "RECORD", Fields: []bq.Field{{Name: "city", Type: "STRING"}}},
		}},
		{Name: "items", Type: "RECORD", Mode: "REPEATED", Fields: []bq.Field{{Name: "sku", Type: "STRING"}}},
	}
	var rows [][]any
	for i := range 7 {
		rows = append(rows, []any{strconv.Itoa(i + 1), map[string]any{"f": []any{}}, []any{}})
	}
	e.fake.TableData["proj-a.sales.orders"] = bqtest.TableData{Info: bq.TableInfo{Type: api.TypeTable, Schema: schema}, Rows: rows}
	e.fake.ListRowsLimit = 3
	p := api.ObjectPath{Project: "proj-a", Dataset: "sales", Table: "orders"}
	raw, err := eng.PreviewRaw(ctx, p, 1, 5)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(raw.Schema, schema) {
		t.Fatalf("the schema keeps its sub-fields: %+v", raw.Schema)
	}
	if !reflect.DeepEqual(raw.Rows, rows[1:6]) || raw.StartIndex != 1 || raw.TotalRows != 7 {
		t.Fatalf("the requested rows as the reader gave them, past short pages: %+v", raw)
	}
	page, err := eng.Preview(ctx, p, 1, 5, format.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Rows) != 5 || page.Rows[0][0].Text != "2" || page.StartIndex != 1 || page.TotalRows != 7 || len(page.Columns) != 3 {
		t.Fatalf("Preview is the same rows, formatted: %+v", page)
	}
	end, err := eng.PreviewRaw(ctx, p, 7, 5)
	if err != nil || end.Rows == nil || len(end.Rows) != 0 || end.TotalRows != 7 {
		t.Fatalf("past the end there are no rows and no error: %+v, %v", end, err)
	}
	if _, err := eng.PreviewRaw(ctx, api.ObjectPath{Project: "x", Dataset: "y", Table: "z"}, 0, 5); !errors.Is(err, ErrUnknownTable) {
		t.Fatalf("%v", err)
	}
	view := api.ObjectPath{Project: "proj-a", Dataset: "sales", Table: "v_orders"}
	if _, err := eng.PreviewRaw(ctx, view, 0, 5); !errors.Is(err, bq.ErrNeedsQuery) {
		t.Fatalf("a view needs a query: %v", err)
	}
}

func TestPreviewReadsPastShortPages(t *testing.T) {
	e, eng := synced(t, "proj-a")
	var rows [][]any
	for i := range 10 {
		rows = append(rows, []any{strconv.Itoa(i + 1), "x"})
	}
	td := e.fake.TableData["proj-a.sales.orders"]
	td.Rows = rows
	e.fake.TableData["proj-a.sales.orders"] = td
	e.fake.ListRowsLimit = 3
	p := api.ObjectPath{Project: "proj-a", Dataset: "sales", Table: "orders"}
	page, err := eng.Preview(ctx, p, 1, 5, format.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Rows) != 5 || page.Rows[0][0].Text != "2" || page.Rows[4][0].Text != "6" || page.StartIndex != 1 || page.TotalRows != 10 {
		t.Fatalf("the requested rows, in order: %+v", page)
	}
	before := len(e.fake.CallsTo("ListRows"))
	page, _ = eng.Preview(ctx, p, 6, 50, format.Options{})
	if len(page.Rows) != 4 || page.Rows[3][0].Text != "10" {
		t.Fatalf("the rest of the table: %+v", page)
	}
	if n := len(e.fake.CallsTo("ListRows")) - before; n != 2 {
		t.Fatalf("rows 7-10 take two calls of 3, and the total ends it without a third: %d calls", n)
	}
}

func TestPreviewOfAShardFamilyReadsTheNewestShard(t *testing.T) {
	e, eng := synced(t, "proj-a")
	e.fake.TableData["proj-a.sales.events_20240102"] = bqtest.TableData{
		Info: bq.TableInfo{Type: api.TypeTable, Schema: []bq.Field{{Name: "u", Type: "STRING"}}},
		Rows: [][]any{{"newest"}},
	}
	page, err := eng.Preview(ctx, api.ObjectPath{Project: "proj-a", Dataset: "sales", Table: "events_YYYYMMDD"}, 0, 10, format.Options{})
	if err != nil || len(page.Rows) != 1 || page.Rows[0][0].Text != "newest" {
		t.Fatalf("%+v %v", page, err)
	}
}

func TestTableDetailCarriesTheRequiredPartitionFilter(t *testing.T) {
	e := newEnv(t, "proj-a")
	tb := bqtest.Table("strict", "day")
	tb.RequirePartitionFilter = true
	e.fake.Projects["proj-a"].Datasets[0].Tables = append(e.fake.Projects["proj-a"].Datasets[0].Tables, tb)
	eng := e.openWithTables()
	fullSync(t, eng)
	if err := eng.ReloadIndex(ctx); err != nil {
		t.Fatal(err)
	}
	d, err := eng.TableDetail(ctx, api.ObjectPath{Project: "proj-a", Dataset: "sales", Table: "strict"})
	if err != nil || !d.Table.RequirePartitionFilter {
		t.Fatalf("%+v %v", d.Table, err)
	}
	d, _ = eng.TableDetail(ctx, api.ObjectPath{Project: "proj-a", Dataset: "sales", Table: "orders"})
	if d.Table.RequirePartitionFilter {
		t.Fatal("a table without the option")
	}
}

func TestRecentsFeedTheEmptyQuery(t *testing.T) {
	_, eng := synced(t, "proj-a")
	r, _ := eng.Search(ctx, "", api.SearchOptions{})
	if !r.Recent || len(r.Results) != 0 {
		t.Fatalf("%+v", r)
	}
	if err := eng.TouchRecent(ctx, api.ObjectPath{Project: "proj-a", Dataset: "us_data", Table: "u1"}); err != nil {
		t.Fatal(err)
	}
	r, _ = eng.Search(ctx, "", api.SearchOptions{})
	if len(r.Results) != 1 || r.Results[0].Path.Table != "u1" {
		t.Fatalf("%+v", r.Results)
	}
}

func TestWatchCatalogReloadsAfterAnotherProcessSyncs(t *testing.T) {
	e := newEnv(t, "proj-a")
	reader := e.openWithTables()
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	changed := reader.WatchCatalog(wctx, 10*time.Millisecond)
	time.Sleep(40 * time.Millisecond)

	writer := e.openWithTables()
	h, _ := writer.StartSync(ctx, api.SyncScope{})
	if _, err := h.Wait(); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(3 * time.Second)
	for {
		select {
		case <-changed:
		case <-deadline:
			t.Fatal("the reader never saw the sync")
		}
		if r, _ := reader.Search(ctx, "orders", api.SearchOptions{TablesOnly: true}); len(r.Results) == 1 {
			return
		}
	}
}

func TestReconcilePrunesWithoutBigQuery(t *testing.T) {
	e, eng := synced(t, "proj-a", "proj-b")
	if err := eng.DeselectProjects("proj-b"); err != nil {
		t.Fatal(err)
	}
	calls := len(e.fake.Calls)
	eng.SetConfig(e.config(shardDates + `ignore = ["proj-a.us_data"]`))
	rec, skipped, err := eng.Reconcile(ctx)
	if err != nil || skipped || !rec.Changed || rec.Pruned.Projects != 0 || rec.Pruned.Datasets != 1 {
		t.Fatalf("%+v skipped=%v err=%v", rec, skipped, err)
	}
	if len(e.fake.Calls) != calls {
		t.Fatal("pruning must not call BigQuery")
	}
	if _, err := eng.TableDetail(ctx, api.ObjectPath{Project: "proj-b", Dataset: "core", Table: "t"}); err != nil {
		t.Fatalf("the deselected project lost its cache: %v", err)
	}
	if ds := eng.Datasets("proj-a"); len(ds) != 1 {
		t.Fatalf("%+v", ds)
	}
}

func TestAutoRefresh(t *testing.T) {
	e := newEnv(t, "proj-a", "proj-b")
	eng := e.openWithTables()
	h, err := eng.AutoRefresh(ctx)
	if err != nil || h == nil {
		t.Fatalf("%v %v", h, err)
	}
	res, _ := h.Wait()
	if res.UnitsOK != 3 {
		t.Fatalf("%+v", res)
	}
	if h, err := eng.AutoRefresh(ctx); err != nil || h != nil {
		t.Fatalf("fresh catalog must not sync: %v %v", h, err)
	}
	e.fake.Calls = nil
	e.now = e.now.Add(25 * time.Hour)
	h2, _ := eng.StartSync(ctx, api.SyncScope{Projects: []string{"proj-b"}})
	if _, err := h2.Wait(); err != nil {
		t.Fatal(err)
	}
	e.fake.Calls = nil
	h, err = eng.AutoRefresh(ctx)
	if err != nil || h == nil {
		t.Fatalf("%v %v", h, err)
	}
	if _, err := h.Wait(); err != nil {
		t.Fatal(err)
	}
	for _, c := range e.fake.CallsTo("ListDatasets") {
		if c.Project != "proj-a" {
			t.Fatalf("only the stale project is refreshed: %+v", c)
		}
	}
}

func TestSetConfigChangesTTL(t *testing.T) {
	e, eng := synced(t, "proj-a")
	e.now = e.now.Add(2 * time.Hour)
	if eng.Projects()[0].Stale {
		t.Fatal("fresh at a 24h TTL")
	}
	eng.SetConfig(e.config(shardDates + `sync_ttl = "1h"`))
	if !eng.Projects()[0].Stale {
		t.Fatal("stale once the TTL drops to 1h")
	}
}

func TestAutoRefreshSyncsANewlySelectedProject(t *testing.T) {
	e := newEnv(t, "proj-a")
	eng := e.openWithTables()
	h, _ := eng.AutoRefresh(ctx)
	if _, err := h.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := eng.SelectProjects("proj-b"); err != nil {
		t.Fatal(err)
	}
	e.fake.Calls = nil
	h, err := eng.AutoRefresh(ctx)
	if err != nil || h == nil {
		t.Fatalf("%v %v", h, err)
	}
	if _, err := h.Wait(); err != nil {
		t.Fatal(err)
	}
	for _, c := range e.fake.CallsTo("ListDatasets") {
		if c.Project != "proj-b" {
			t.Fatalf("only the new project is synced: %+v", c)
		}
	}
	if st, _ := eng.Status(ctx); st.SyncNeeded {
		t.Fatalf("both projects are synced: %+v", st)
	}
}

func TestUnreadSyncEventsDoNotLeakThePump(t *testing.T) {
	e := newEnv(t, "proj-a", "proj-b")
	eng := e.openWithTables()
	h, _ := eng.StartSync(ctx, api.SyncScope{})
	if _, err := h.Wait(); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-h.Events():
		if ok {
			for range h.Events() {
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the event channel must close once Wait has returned")
	}
}

func TestOperationsAfterCloseFailCleanly(t *testing.T) {
	e := newEnv(t, "proj-a")
	eng := e.openWithTables()
	e.fake.OnQuery = func(string) bqtest.QueryScript { return bqtest.Numbers(3) }
	run := eng.StartRun(ctx, runs.Request{SQL: "select"}).Wait()
	eng.Close()
	if err := eng.TouchRecent(ctx, api.ObjectPath{Project: "p", Dataset: "d", Table: "t"}); !errors.Is(err, ErrClosed) {
		t.Fatalf("%v", err)
	}
	for _, scope := range []api.SyncScope{{}, {Projects: []string{"proj-a"}}} {
		if _, err := eng.StartSync(ctx, scope); !errors.Is(err, ErrClosed) {
			t.Fatalf("a sync of %v after Close: %v", scope.Projects, err)
		}
	}
	dir := filepath.Join(t.TempDir(), "new")
	if _, err := eng.StartExport(ctx, run.ID, filepath.Join(dir, "out.csv"), export.CSV); !errors.Is(err, ErrClosed) {
		t.Fatalf("an export after Close: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an export after Close made its directory: %v", err)
	}
	if _, ok := <-eng.WatchCatalog(ctx, time.Millisecond); ok {
		t.Fatal("a catalog watcher started after Close")
	}
	h, err := e.openWithTables().StartSync(ctx, api.SyncScope{})
	if err != nil {
		t.Fatalf("the closed engine kept the sync lock: %v", err)
	}
	if _, err := h.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestCloseStopsTheCatalogWatcher(t *testing.T) {
	e := newEnv(t, "proj-a")
	eng := e.openWithTables()
	changed := eng.WatchCatalog(ctx, time.Millisecond)
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case _, ok := <-changed:
			if !ok {
				return
			}
		default:
			t.Fatal("Close returned while the catalog watcher still ran")
		}
	}
}

func TestCloseStopsACatalogWatcherWaitingForAConnection(t *testing.T) {
	e := newEnv(t, "proj-a")
	eng := e.openWithTables()
	db := eng.catalog.DB()
	for range db.Stats().MaxOpenConnections - 1 {
		held, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Close()
	}
	waitsBefore := db.Stats().WaitCount
	eng.WatchCatalog(ctx, time.Millisecond)
	waitFor(t, "the watcher waiting for a connection to reload the index", func() bool { return db.Stats().WaitCount > waitsBefore })
	closed := make(chan error, 1)
	go func() { closed <- eng.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		db.Close()
		t.Fatal("Close hung behind a catalog watcher waiting for a connection")
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestDetailRejectsAStaleIndexEntry(t *testing.T) {
	e, eng := synced(t, "proj-a")
	e.fake.Projects["proj-a"].Datasets[1].Tables = nil
	other := e.openWithTables()
	h, _ := other.StartSync(ctx, api.SyncScope{})
	if _, err := h.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.TableDetail(ctx, api.ObjectPath{Project: "proj-a", Dataset: "us_data", Table: "u1"}); !errors.Is(err, ErrUnknownTable) {
		t.Fatalf("%v", err)
	}
}

func TestNoSampleByTableType(t *testing.T) {
	for _, typ := range []api.TableType{api.TypeTable, api.TypeSnapshot, api.TypeClone, api.TypeOther, ""} {
		if got := NoSample(typ); got != SampleFree {
			t.Errorf("%q has a free Sample, got %v", typ, got)
		}
	}
	for typ, want := range map[api.TableType]NoSampleReason{
		api.TypeView: NoSampleView, api.TypeMView: NoSampleMView, api.TypeExternal: NoSampleExternal,
	} {
		if got := NoSample(typ); got != want {
			t.Errorf("%q: %v, want %v", typ, got, want)
		}
	}
}

func TestHandoffRendersEachKind(t *testing.T) {
	_, eng := synced(t, "proj-a")
	p := api.ObjectPath{Project: "proj-a", Dataset: "sales", Table: "orders"}
	items := handoff.Items(handoff.Situation{Table: &p})
	md, err := eng.Handoff(ctx, items[0])
	if err != nil || !strings.HasPrefix(md, "## `proj-a.sales.orders`") {
		t.Fatalf("%q %v", md, err)
	}
	js, err := eng.Handoff(ctx, items[1])
	if err != nil || !strings.Contains(js, `"table": "proj-a.sales.orders"`) {
		t.Fatalf("%q %v", js, err)
	}
	r := api.RunInfo{ID: 4, State: api.RunFailed, SQL: "select nope", Error: &api.QueryError{Message: "Unrecognized name: nope"}}
	for _, it := range handoff.Items(handoff.Situation{Run: &r}) {
		got, err := eng.Handoff(ctx, it)
		if err != nil || !strings.Contains(got, "select nope") {
			t.Fatalf("%s: %q %v", it.Kind, got, err)
		}
	}
	if _, err := eng.Handoff(ctx, handoff.Item{Kind: handoff.KindQueryError}); err == nil {
		t.Fatal("a Run without an error has no query-error hand-off")
	}
	if _, err := eng.Handoff(ctx, handoff.Item{Kind: "nope"}); err == nil {
		t.Fatal("an unknown kind is an error")
	}
}
