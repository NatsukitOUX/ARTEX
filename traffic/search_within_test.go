package traffic

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
)

// SearchWithin is the search a task-confined caller uses. Its answer must be
// a function of the exchanges named and nothing else: not what other
// exchanges exist on the host, how many, how recent, or what they contain.
func TestSearchWithinDependsOnlyOnTheNamedExchanges(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	const host = "192.168.50.7"
	seed := func(id string, ts int64, path, body string) {
		t.Helper()
		url := "http://" + host + ":8080" + path
		res, err := tr.db.Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path) VALUES(?,?,?,'GET',?,?,200,'text/plain',0,?,'')`,
			id, ts, host, path, url, len(body))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tr.db.Exec(`INSERT INTO exchange_bodies(id,req_head,resp_head,req_body,resp_body) VALUES(?,?,'HTTP/1.1 200 OK',?,?)`, id, "GET "+path+" HTTP/1.1", []byte{}, []byte(body)); err != nil {
			t.Fatal(err)
		}
		if tr.fts {
			rowid, _ := res.LastInsertId()
			if _, err := tr.db.Exec(`INSERT INTO ex_fts(rowid,content) VALUES(?,?)`, rowid, body); err != nil {
				t.Fatal(err)
			}
		}
	}
	var own []string
	for n := 1; n <= 7; n++ {
		id := fmt.Sprintf("own-%d", n)
		own = append(own, id)
		// own-3 and own-4 share a timestamp: ties must not depend on
		// anything outside the set either.
		ts := int64(n * 100)
		if n == 4 {
			ts = 300
		}
		seed(id, ts, fmt.Sprintf("/shared/item/%d", n), fmt.Sprintf("shared marker text, own body %d", n))
	}
	type query struct {
		contains, body string
		page, limit    int
	}
	var queries []query
	for _, limit := range []int{0, 1, 2, 3, 10, 50} {
		for page := -1; page <= 8; page++ {
			queries = append(queries, query{"", "", page, limit}, query{"shared", "", page, limit}, query{"item/3", "", page, limit}, query{"nothing-matches", "", page, limit})
			if tr.fts {
				queries = append(queries, query{"", "shared marker", page, limit}, query{"shared", "own body 5", page, limit})
			}
		}
	}
	snapshot := func() [][]ExchangeMeta {
		t.Helper()
		out := make([][]ExchangeMeta, len(queries))
		for n, q := range queries {
			rows, err := tr.SearchWithin(own, host+":8080", q.contains, q.body, q.page, q.limit)
			if err != nil {
				t.Fatalf("%+v: %v", q, err)
			}
			for _, row := range rows {
				if len(row.ID) < 4 || row.ID[:4] != "own-" {
					t.Fatalf("%+v returned %s", q, row.ID)
				}
			}
			out[n] = rows
		}
		return out
	}
	alone := snapshot()
	// Without another exchange in the store: newest first, three by default.
	if got := alone[1]; len(got) != 3 || got[0].ID != "own-7" || got[1].ID != "own-6" || got[2].ID != "own-5" {
		t.Fatalf("default page of the set alone: %+v", got)
	}

	// Forty exchanges of other tasks on the same host and port: newer, older
	// and at the same timestamps, with the same URL parts and body text.
	for n := 1; n <= 40; n++ {
		ts := int64(10000 + n)
		switch {
		case n%5 == 0:
			ts = int64(n) // older than everything
		case n%7 == 0:
			ts = 300 // a tie with own-3 and own-4
		}
		seed(fmt.Sprintf("FOREIGN-%02d", n), ts, fmt.Sprintf("/shared/item/%d", n%9), fmt.Sprintf("shared marker text, own body %d, FOREIGN secret %d", n%9, n))
	}
	// The unconfined search is what the confinement is for: its first page
	// on this host is all foreign.
	open, err := tr.query(host+":8080", "", "", 0, 3)
	if err != nil || len(open) != 3 {
		t.Fatalf("unconfined search: %v %v", open, err)
	}
	for _, row := range open {
		if row.ID[:4] == "own-" {
			t.Fatalf("the fixture does not bury the set: unconfined first page has %s", row.ID)
		}
	}
	crowded := snapshot()
	for n := range queries {
		if !reflect.DeepEqual(alone[n], crowded[n]) {
			t.Errorf("%+v changed with other exchanges in the store:\n alone:   %+v\n crowded: %+v", queries[n], alone[n], crowded[n])
		}
	}
	// And again with those exchanges gone.
	if _, err := tr.db.Exec(`DELETE FROM exchanges WHERE id LIKE 'FOREIGN-%'`); err != nil {
		t.Fatal(err)
	}
	if after := snapshot(); !reflect.DeepEqual(alone, after) {
		t.Error("the answers changed after the other exchanges were deleted")
	}

	// The edges.
	if rows, err := tr.SearchWithin(nil, host, "", "", 0, 10); err != nil || rows != nil {
		t.Errorf("no ids: %v %v", rows, err)
	}
	if rows, err := tr.SearchWithin([]string{"no-such-exchange", ""}, host, "", "", 0, 10); err != nil || len(rows) != 0 {
		t.Errorf("unknown ids: %v %v", rows, err)
	}
	if _, err := tr.SearchWithin(own, "  ", "", "", 0, 10); err == nil {
		t.Error("a search without a host was accepted")
	}
	if rows, err := tr.SearchWithin(own, "192.168.50.8", "", "", 0, 10); err != nil || len(rows) != 0 {
		t.Errorf("another host: %v %v", rows, err)
	}
	if rows, err := tr.SearchWithin(own, host+":9999", "", "", 0, 10); err != nil || len(rows) != 0 {
		t.Errorf("another port: %v %v", rows, err)
	}
	many := make([]string, MaxSearchWithin+1)
	for n := range many {
		many[n] = fmt.Sprintf("id-%d", n)
	}
	if _, err := tr.SearchWithin(many, host, "", "", 0, 10); !errors.Is(err, ErrSearchWithinTooMany) {
		t.Errorf("too many ids: %v", err)
	}
	if rows, err := tr.SearchWithin(append(many[:MaxSearchWithin-7], own...), host, "", "", 0, 10); err != nil || len(rows) != 7 {
		t.Errorf("the largest set: %d rows, %v", len(rows), err)
	}
	// An id that is SQL is a value, not SQL.
	if rows, err := tr.SearchWithin([]string{"x') OR 1=1 --", "own-1"}, host, "", "", 0, 10); err != nil || len(rows) != 1 || rows[0].ID != "own-1" {
		t.Errorf("an id with SQL in it: %v %v", rows, err)
	}
	t.Logf("%d queries compared; full-text index: %v", len(queries), tr.fts)
}
