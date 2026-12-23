package catalogue

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/go-kit/kit/log"
	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	stdopentracing "github.com/opentracing/opentracing-go"
	"golang.org/x/net/context"
	"gopkg.in/DATA-DOG/go-sqlmock.v1"
)

func newMockService(t *testing.T) (Service, sqlmock.Sqlmock, func()) {
	logger = log.NewLogfmtLogger(os.Stderr)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("an error '%s' was not expected when opening stub database connection", err)
	}
	return NewCatalogueService(sqlx.NewDb(db, "sqlmock"), logger), mock, func() { db.Close() }
}

func TestReserveTakesAllLinesInOneTransaction(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	// Lines for the same sock are added together; socks are updated in id order.
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE sock SET count = count - ").WithArgs(int64(3), "a", int64(3)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count = count - ").WithArgs(int64(1), "b", int64(1)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	shortages, err := s.Reserve("", []StockItem{{"b", 1}, {"a", 2}, {"a", 1}})
	if err != nil || shortages != nil {
		t.Fatalf("Reserve: want no error and no shortages, have %v, %v", shortages, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %s", err)
	}
}

func TestReserveRollsBackAndReportsShortages(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	mock.ExpectBegin()
	mock.ExpectExec("UPDATE sock SET count = count - ").WithArgs(int64(1), "a", int64(1)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count = count - ").WithArgs(int64(2), "holy", int64(2)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT name, count FROM sock").WithArgs("holy").
		WillReturnRows(sqlmock.NewRows([]string{"name", "count"}).AddRow("Holy", 1))
	mock.ExpectRollback()

	shortages, err := s.Reserve("", []StockItem{{"a", 1}, {"holy", 2}})
	if err != ErrOutOfStock {
		t.Fatalf("Reserve: want ErrOutOfStock, have %v", err)
	}
	want := []Shortage{{ID: "holy", Name: "Holy", Requested: 2, Available: 1}}
	if !reflect.DeepEqual(want, shortages) {
		t.Errorf("Reserve shortages: want %v, have %v", want, shortages)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations (the transaction must be rolled back, not committed): %s", err)
	}
}

func TestReserveUnknownSockIsNotFound(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	mock.ExpectBegin()
	mock.ExpectExec("UPDATE sock SET count = count - ").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT name, count FROM sock").WillReturnRows(sqlmock.NewRows([]string{"name", "count"}))
	mock.ExpectRollback()

	if _, err := s.Reserve("", []StockItem{{"nope", 1}}); err != ErrNotFound {
		t.Errorf("Reserve(unknown): want ErrNotFound, have %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %s", err)
	}
}

func TestReserveRejectsInvalidRequestsWithoutTouchingTheDatabase(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	for _, items := range [][]StockItem{
		nil,
		{},
		{{"a", 0}},
		{{"a", -3}},
		{{"", 1}},
		{{"a", maxQuantity + 1}},
		{{"a", maxQuantity}, {"a", 1}},
	} {
		if _, err := s.Reserve("", items); err != ErrInvalidStockRequest {
			t.Errorf("Reserve(%v): want ErrInvalidStockRequest, have %v", items, err)
		}
		if _, err := s.Reserve("order-1", items); err != ErrInvalidStockRequest {
			t.Errorf("Reserve(order-1, %v): want ErrInvalidStockRequest, have %v", items, err)
		}
		if err := s.Release("", items); err != ErrInvalidStockRequest {
			t.Errorf("Release(%v): want ErrInvalidStockRequest, have %v", items, err)
		}
	}
	// Malformed reservation ids are refused before the database is touched.
	for _, id := range []string{"has space", "semi;colon", "quote'", strings.Repeat("a", 65)} {
		if _, err := s.Reserve(id, []StockItem{{"a", 1}}); err != ErrInvalidStockRequest {
			t.Errorf("Reserve(%q): want ErrInvalidStockRequest, have %v", id, err)
		}
		if err := s.Release(id, nil); err != ErrInvalidStockRequest {
			t.Errorf("Release(%q): want ErrInvalidStockRequest, have %v", id, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("the database must not be used for invalid requests: %s", err)
	}
}

func TestReleasePutsStockBack(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	mock.ExpectBegin()
	mock.ExpectExec("UPDATE sock SET count = count \\+ ").WithArgs(int64(2), "holy").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if err := s.Release("", []StockItem{{"holy", 1}, {"holy", 1}}); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %s", err)
	}
}

func TestReleaseUnknownSockRollsBack(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	mock.ExpectBegin()
	mock.ExpectExec("UPDATE sock SET count = count \\+ ").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	if err := s.Release("", []StockItem{{"nope", 1}}); err != ErrNotFound {
		t.Errorf("Release(unknown): want ErrNotFound, have %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %s", err)
	}
}

// ---- keyed (idempotent) reservations ----

func expectReservationTable(mock sqlmock.Sqlmock) {
	mock.ExpectExec("CREATE TABLE IF NOT EXISTS stock_reservation").WillReturnResult(sqlmock.NewResult(0, 0))
}

func TestKeyedReserveRecordsTheReservationWithTheStockChange(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	expectReservationTable(mock)
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO stock_reservation").
		WithArgs("order-1", `[{"id":"a","quantity":3},{"id":"b","quantity":1}]`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count = count - ").WithArgs(int64(3), "a", int64(3)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count = count - ").WithArgs(int64(1), "b", int64(1)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	// The table is only created once per process.
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT items FROM stock_reservation").WithArgs("order-2").
		WillReturnRows(sqlmock.NewRows([]string{"items"}))
	mock.ExpectRollback()

	if shortages, err := s.Reserve("order-1", []StockItem{{"b", 1}, {"a", 2}, {"a", 1}}); err != nil || shortages != nil {
		t.Fatalf("Reserve: want no error and no shortages, have %v, %v", shortages, err)
	}
	if err := s.Release("order-2", nil); err != nil {
		t.Fatalf("Release(order-2): %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %s", err)
	}
}

func TestKeyedReserveTwiceTakesStockOnce(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	expectReservationTable(mock)
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO stock_reservation").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'order-1' for key 'PRIMARY'"})
	mock.ExpectRollback()

	if shortages, err := s.Reserve("order-1", []StockItem{{"a", 1}}); err != nil || shortages != nil {
		t.Fatalf("Reserve (retry): want idempotent success, have %v, %v", shortages, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("a repeated reservation must not touch stock: %s", err)
	}
}

func TestKeyedReserveShortageRecordsNothing(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	expectReservationTable(mock)
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO stock_reservation").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count = count - ").WithArgs(int64(2), "holy", int64(2)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT name, count FROM sock").WithArgs("holy").
		WillReturnRows(sqlmock.NewRows([]string{"name", "count"}).AddRow("Holy", 1))
	mock.ExpectRollback()

	if _, err := s.Reserve("order-1", []StockItem{{"holy", 2}}); err != ErrOutOfStock {
		t.Fatalf("Reserve: want ErrOutOfStock, have %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("the reservation row must be rolled back with the stock: %s", err)
	}
}

func TestKeyedReserveOtherInsertErrorIsADatabaseError(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	expectReservationTable(mock)
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO stock_reservation").WillReturnError(errors.New("connection reset"))
	mock.ExpectRollback()

	if _, err := s.Reserve("order-1", []StockItem{{"a", 1}}); err != ErrDBConnection {
		t.Fatalf("Reserve: want ErrDBConnection, have %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %s", err)
	}
}

func TestKeyedReleaseRestoresExactlyWhatWasTakenOnce(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	expectReservationTable(mock)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT items FROM stock_reservation WHERE id = \\? FOR UPDATE").WithArgs("order-1").
		WillReturnRows(sqlmock.NewRows([]string{"items"}).AddRow(`[{"id":"a","quantity":3},{"id":"b","quantity":1}]`))
	mock.ExpectExec("DELETE FROM stock_reservation").WithArgs("order-1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count = count \\+ ").WithArgs(int64(3), "a").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count = count \\+ ").WithArgs(int64(1), "b").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	// Second release of the same id: the row is gone, so nothing is restored.
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT items FROM stock_reservation").WithArgs("order-1").
		WillReturnRows(sqlmock.NewRows([]string{"items"}))
	mock.ExpectRollback()

	// The items sent with a keyed release are ignored: the stored reservation decides what goes back.
	if err := s.Release("order-1", []StockItem{{"a", 999}}); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := s.Release("order-1", []StockItem{{"a", 999}}); err != nil {
		t.Fatalf("Release (again): want a no-op, have %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %s", err)
	}
}

func TestReservationTableIsRetriedWhenTheDatabaseWasDown(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	mock.ExpectExec("CREATE TABLE IF NOT EXISTS stock_reservation").WillReturnError(errors.New("db down"))
	expectReservationTable(mock)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT items FROM stock_reservation").WillReturnRows(sqlmock.NewRows([]string{"items"}))
	mock.ExpectRollback()

	if err := s.Release("order-1", nil); err != ErrDBConnection {
		t.Fatalf("Release with db down: want ErrDBConnection, have %v", err)
	}
	if err := s.Release("order-1", nil); err != nil {
		t.Fatalf("Release after db recovered: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %s", err)
	}
}

// ---- restock of returned items (once per id) ----

func expectRestockTable(mock sqlmock.Sqlmock) {
	mock.ExpectExec("CREATE TABLE IF NOT EXISTS stock_restock").WillReturnResult(sqlmock.NewResult(0, 0))
}

func TestRestockRecordsTheIdWithTheStockChange(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	expectRestockTable(mock)
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO stock_restock").
		WithArgs("order-1-R1", `[{"id":"a","quantity":2},{"id":"b","quantity":1}]`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count = count \\+ ").WithArgs(int64(2), "a").WillReturnResult(sqlmock.NewResult(0, 1))
	// A sock removed from the catalogue since is skipped, not an error.
	mock.ExpectExec("UPDATE sock SET count = count \\+ ").WithArgs(int64(1), "b").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()

	if err := s.Restock("order-1-R1", []StockItem{{"b", 1}, {"a", 1}, {"a", 1}}); err != nil {
		t.Fatalf("Restock: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %s", err)
	}
}

func TestRestockTwiceRestocksOnce(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	expectRestockTable(mock)
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO stock_restock").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'order-1-R1' for key 'PRIMARY'"})
	mock.ExpectRollback()

	if err := s.Restock("order-1-R1", []StockItem{{"a", 1}}); err != nil {
		t.Fatalf("Restock (retry): want idempotent success, have %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("a repeated restock must not touch stock: %s", err)
	}
}

func TestRestockDatabaseErrorRollsBack(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	expectRestockTable(mock)
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO stock_restock").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sock SET count = count \\+ ").WillReturnError(errors.New("connection reset"))
	mock.ExpectRollback()

	if err := s.Restock("order-1-R1", []StockItem{{"a", 1}}); err != ErrDBConnection {
		t.Fatalf("Restock: want ErrDBConnection, have %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("the restock row must be rolled back with the stock: %s", err)
	}
}

func TestRestockRejectsInvalidRequestsWithoutTouchingTheDatabase(t *testing.T) {
	s, mock, done := newMockService(t)
	defer done()

	for _, id := range []string{"", "has space", "quote'", strings.Repeat("a", 65)} {
		if err := s.Restock(id, []StockItem{{"a", 1}}); err != ErrInvalidStockRequest {
			t.Errorf("Restock(%q): want ErrInvalidStockRequest, have %v", id, err)
		}
	}
	for _, items := range [][]StockItem{nil, {}, {{"a", 0}}, {{"", 1}}} {
		if err := s.Restock("order-1-R1", items); err != ErrInvalidStockRequest {
			t.Errorf("Restock(%v): want ErrInvalidStockRequest, have %v", items, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("the database must not be used for invalid requests: %s", err)
	}
}

func TestRestockHTTP(t *testing.T) {
	fake := &fakeStockService{}
	rec, _ := post(t, fake, "/stock/restock", `{"restockId":"order-1-R1","items":[{"id":"holy","quantity":1}]}`)
	if rec.Code != http.StatusOK {
		t.Errorf("restock: want 200, have %d", rec.Code)
	}
	if fake.gotID != "order-1-R1" || !reflect.DeepEqual(fake.got, []StockItem{{"holy", 1}}) {
		t.Errorf("restock: request not decoded, service got %q %v", fake.gotID, fake.got)
	}
	rec, _ = post(t, &fakeStockService{err: ErrInvalidStockRequest}, "/stock/restock", `{}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("restock invalid: want 400, have %d", rec.Code)
	}
}

func TestRestockNeedsTheInternalTokenWhenSet(t *testing.T) {
	InternalToken = "s3cret"
	defer func() { InternalToken = "" }()
	body := `{"restockId":"order-1-R1","items":[{"id":"holy","quantity":1}]}`
	tracer := stdopentracing.NoopTracer{}

	for _, token := range []string{"", "wrong", "s3cret ", "S3CRET"} {
		fake := &fakeStockService{}
		handler := MakeHTTPHandler(context.Background(), MakeEndpoints(fake, tracer), "./images/", log.NewNopLogger(), tracer)
		req, _ := http.NewRequest("POST", "/stock/restock", strings.NewReader(body))
		if token != "" {
			req.Header.Set(InternalTokenHeader, token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("token %q: want 401, have %d", token, rec.Code)
		}
		if fake.got != nil {
			t.Errorf("token %q: the service must not be called, got %v", token, fake.got)
		}
	}

	fake := &fakeStockService{}
	handler := MakeHTTPHandler(context.Background(), MakeEndpoints(fake, tracer), "./images/", log.NewNopLogger(), tracer)
	req, _ := http.NewRequest("POST", "/stock/restock", strings.NewReader(body))
	req.Header.Set(InternalTokenHeader, "s3cret")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || fake.gotID != "order-1-R1" {
		t.Errorf("right token: want 200 and the restock made, have %d %q", rec.Code, fake.gotID)
	}

	// Reserve and release are unchanged (only orders calls them).
	rec, _ = post(t, &fakeStockService{}, "/stock/release", `{"reservationId":"order-1"}`)
	if rec.Code != http.StatusOK {
		t.Errorf("release without a token: want 200, have %d", rec.Code)
	}
}

// ---- HTTP transport ----

// fakeStockService answers Reserve/Release with fixed results; the read methods are unused here.
type fakeStockService struct {
	shortages []Shortage
	err       error
	got       []StockItem
	gotID     string
}

func (f *fakeStockService) List(tags []string, order string, pageNum, pageSize int) ([]Sock, error) {
	return nil, nil
}
func (f *fakeStockService) Count(tags []string) (int, error) { return 0, nil }
func (f *fakeStockService) Get(id string) (Sock, error)      { return Sock{}, nil }
func (f *fakeStockService) Tags() ([]string, error)          { return nil, nil }
func (f *fakeStockService) Health() []Health                 { return nil }
func (f *fakeStockService) Reserve(id string, items []StockItem) ([]Shortage, error) {
	f.gotID = id
	f.got = items
	return f.shortages, f.err
}
func (f *fakeStockService) Release(id string, items []StockItem) error {
	f.gotID = id
	f.got = items
	return f.err
}
func (f *fakeStockService) Restock(id string, items []StockItem) error {
	f.gotID = id
	f.got = items
	return f.err
}

func post(t *testing.T, svc Service, path, body string) (*httptest.ResponseRecorder, map[string]interface{}) {
	tracer := stdopentracing.NoopTracer{}
	handler := MakeHTTPHandler(context.Background(), MakeEndpoints(svc, tracer), "./images/", log.NewNopLogger(), tracer)
	req, _ := http.NewRequest("POST", path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var decoded map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &decoded)
	return rec, decoded
}

func TestReserveHTTPStatusCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		svc  *fakeStockService
		want int
	}{
		{"ok", &fakeStockService{}, http.StatusOK},
		{"out of stock", &fakeStockService{err: ErrOutOfStock, shortages: []Shortage{{ID: "holy", Name: "Holy", Requested: 2, Available: 1}}}, http.StatusConflict},
		{"invalid", &fakeStockService{err: ErrInvalidStockRequest}, http.StatusBadRequest},
		{"unknown sock", &fakeStockService{err: ErrNotFound}, http.StatusNotFound},
	} {
		rec, body := post(t, tc.svc, "/stock/reserve", `{"items":[{"id":"holy","quantity":2}]}`)
		if rec.Code != tc.want {
			t.Errorf("%s: want HTTP %d, have %d (%s)", tc.name, tc.want, rec.Code, rec.Body.String())
		}
		if !reflect.DeepEqual(tc.svc.got, []StockItem{{"holy", 2}}) {
			t.Errorf("%s: request not decoded, service got %v", tc.name, tc.svc.got)
		}
		if tc.want == http.StatusConflict {
			items, ok := body["items"].([]interface{})
			if !ok || len(items) != 1 || items[0].(map[string]interface{})["name"] != "Holy" {
				t.Errorf("out of stock: want the shortage in the body, have %s", rec.Body.String())
			}
		}
	}
}

func TestReleaseHTTPAndBadJSON(t *testing.T) {
	fake := &fakeStockService{}
	rec, _ := post(t, fake, "/stock/release", `{"reservationId":"order-1","items":[{"id":"holy","quantity":1}]}`)
	if rec.Code != http.StatusOK {
		t.Errorf("release: want 200, have %d", rec.Code)
	}
	if fake.gotID != "order-1" {
		t.Errorf("release: reservationId not decoded, service got %q", fake.gotID)
	}
	// Malformed JSON reaches the service as an empty request, which the real service rejects (400).
	s, _, done := newMockService(t)
	defer done()
	rec, _ = post(t, s, "/stock/reserve", `not json`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad JSON: want 400, have %d (%s)", rec.Code, rec.Body.String())
	}
}
