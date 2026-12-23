package catalogue

// stock.go contains stock reservation: orders reserve the socks they sell (and release them again when an
// order fails or is cancelled). The sock.count column is the single source of truth for stock.
//
// Reservations made with a reservation id are idempotent and exact:
//   - reserving an id that already exists does nothing (a retry after a timeout can't take stock twice);
//   - releasing an id puts back exactly what that reservation took, once; releasing an unknown id does nothing
//     (so a release can never restore stock that was not taken, nor restore it twice).
// The id and what it took are stored in stock_reservation in the same transaction as the stock change.
// Calls without an id (orders placed before reservation ids existed) keep the old item-based behaviour.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"sync"

	"github.com/go-sql-driver/mysql"
)

// StockItem is one line of a reservation: a sock and how many of it.
type StockItem struct {
	ID       string `json:"id"`
	Quantity int    `json:"quantity"`
}

// Shortage describes a sock that does not have enough stock for a reservation.
type Shortage struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Requested int    `json:"requested"`
	Available int    `json:"available"`
}

// ErrOutOfStock is returned when at least one sock does not have enough stock. Nothing is reserved.
var ErrOutOfStock = errors.New("out of stock")

// ErrInvalidStockRequest is returned for an empty request, a missing sock id, a quantity below 1 or a
// malformed reservation id.
var ErrInvalidStockRequest = errors.New("invalid stock request")

// maxQuantity bounds a single line, to keep arithmetic on the INT column well away from overflow.
const maxQuantity = 1000000

// mysqlDuplicateEntry is MySQL's error number for a duplicate primary key.
const mysqlDuplicateEntry = 1062

var reservationIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

const createReservationTable = "CREATE TABLE IF NOT EXISTS stock_reservation (" +
	"id VARCHAR(64) NOT NULL PRIMARY KEY, " +
	"items TEXT NOT NULL, " +
	"created TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP)"

// schemaOnce creates the reservation table the first time it's needed, retrying on later calls if the
// database wasn't reachable (the service must still start when the database isn't up yet).
type schemaOnce struct {
	mu    sync.Mutex
	ready bool
}

func (s *catalogueService) ensureReservationTable() error {
	s.schema.mu.Lock()
	defer s.schema.mu.Unlock()
	if s.schema.ready {
		return nil
	}
	if _, err := s.db.Exec(createReservationTable); err != nil {
		s.logger.Log("database error", err)
		return ErrDBConnection
	}
	s.schema.ready = true
	return nil
}

// mergeItems validates the lines and adds up quantities per sock. The result is sorted by id so that
// concurrent reservations lock rows in the same order and cannot deadlock each other.
func mergeItems(items []StockItem) ([]StockItem, error) {
	if len(items) == 0 {
		return nil, ErrInvalidStockRequest
	}
	totals := map[string]int{}
	for _, item := range items {
		if item.ID == "" || item.Quantity < 1 || item.Quantity > maxQuantity {
			return nil, ErrInvalidStockRequest
		}
		totals[item.ID] += item.Quantity
		if totals[item.ID] > maxQuantity {
			return nil, ErrInvalidStockRequest
		}
	}
	ids := make([]string, 0, len(totals))
	for id := range totals {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	merged := make([]StockItem, len(ids))
	for i, id := range ids {
		merged[i] = StockItem{ID: id, Quantity: totals[id]}
	}
	return merged, nil
}

// Reserve takes stock for every line, all or nothing, in one transaction. Each line only succeeds if the
// sock still has enough stock (UPDATE ... WHERE count >= n), so concurrent orders cannot oversell.
// When any line is short, nothing is reserved and the shortages are returned with ErrOutOfStock.
// With a reservationID the call is idempotent: an id that was already reserved returns success unchanged.
func (s *catalogueService) Reserve(reservationID string, items []StockItem) ([]Shortage, error) {
	if reservationID != "" && !reservationIDPattern.MatchString(reservationID) {
		return nil, ErrInvalidStockRequest
	}
	merged, err := mergeItems(items)
	if err != nil {
		return nil, err
	}
	if reservationID != "" {
		if err := s.ensureReservationTable(); err != nil {
			return nil, err
		}
	}
	tx, err := s.db.Beginx()
	if err != nil {
		s.logger.Log("database error", err)
		return nil, ErrDBConnection
	}
	if reservationID != "" {
		// Recording the id first also serialises concurrent attempts with the same id: the second waits on
		// the primary key, then sees the duplicate once the first commits.
		stored, _ := json.Marshal(merged)
		if _, err := tx.Exec("INSERT INTO stock_reservation (id, items) VALUES (?, ?)", reservationID, string(stored)); err != nil {
			tx.Rollback()
			if mysqlErr, ok := err.(*mysql.MySQLError); ok && mysqlErr.Number == mysqlDuplicateEntry {
				return nil, nil // already reserved: idempotent success
			}
			s.logger.Log("database error", err)
			return nil, ErrDBConnection
		}
	}
	var shortages []Shortage
	for _, item := range merged {
		res, err := tx.Exec("UPDATE sock SET count = count - ? WHERE sock_id = ? AND count >= ?",
			item.Quantity, item.ID, item.Quantity)
		if err != nil {
			tx.Rollback()
			s.logger.Log("database error", err)
			return nil, ErrDBConnection
		}
		affected, err := res.RowsAffected()
		if err != nil {
			tx.Rollback()
			s.logger.Log("database error", err)
			return nil, ErrDBConnection
		}
		if affected > 0 {
			continue
		}
		// Not enough stock, or no such sock: find out which.
		var current struct {
			Name  string `db:"name"`
			Count int    `db:"count"`
		}
		err = tx.Get(&current, "SELECT name, count FROM sock WHERE sock_id = ?", item.ID)
		if err == sql.ErrNoRows {
			tx.Rollback()
			return nil, ErrNotFound
		}
		if err != nil {
			tx.Rollback()
			s.logger.Log("database error", err)
			return nil, ErrDBConnection
		}
		shortages = append(shortages, Shortage{
			ID: item.ID, Name: current.Name, Requested: item.Quantity, Available: current.Count,
		})
	}
	if len(shortages) > 0 {
		tx.Rollback()
		return shortages, ErrOutOfStock
	}
	if err := tx.Commit(); err != nil {
		s.logger.Log("database error", err)
		return nil, ErrDBConnection
	}
	return nil, nil
}

// Release puts stock back, all or nothing, in one transaction (a failed or cancelled order).
// With a reservationID it restores exactly what that reservation took and forgets it; an unknown id
// (never reserved, or already released) changes nothing and succeeds. The items are then ignored.
// Without an id (orders placed before reservation ids) it adds the given items back.
func (s *catalogueService) Release(reservationID string, items []StockItem) error {
	if reservationID == "" {
		return s.releaseItems(items)
	}
	if !reservationIDPattern.MatchString(reservationID) {
		return ErrInvalidStockRequest
	}
	if err := s.ensureReservationTable(); err != nil {
		return err
	}
	tx, err := s.db.Beginx()
	if err != nil {
		s.logger.Log("database error", err)
		return ErrDBConnection
	}
	var stored string
	err = tx.Get(&stored, "SELECT items FROM stock_reservation WHERE id = ? FOR UPDATE", reservationID)
	if err == sql.ErrNoRows {
		tx.Rollback()
		return nil // nothing reserved under this id (or already released): nothing to put back
	}
	if err != nil {
		tx.Rollback()
		s.logger.Log("database error", err)
		return ErrDBConnection
	}
	var taken []StockItem
	if err := json.Unmarshal([]byte(stored), &taken); err != nil {
		tx.Rollback()
		s.logger.Log("corrupt reservation", reservationID, "err", err)
		return ErrDBConnection
	}
	if _, err := tx.Exec("DELETE FROM stock_reservation WHERE id = ?", reservationID); err != nil {
		tx.Rollback()
		s.logger.Log("database error", err)
		return ErrDBConnection
	}
	for _, item := range taken {
		// A sock removed from the catalogue since has nowhere to go back to; skip it rather than block.
		if _, err := tx.Exec("UPDATE sock SET count = count + ? WHERE sock_id = ?", item.Quantity, item.ID); err != nil {
			tx.Rollback()
			s.logger.Log("database error", err)
			return ErrDBConnection
		}
	}
	if err := tx.Commit(); err != nil {
		s.logger.Log("database error", err)
		return ErrDBConnection
	}
	return nil
}

const createRestockTable = "CREATE TABLE IF NOT EXISTS stock_restock (" +
	"id VARCHAR(64) NOT NULL PRIMARY KEY, " +
	"items TEXT NOT NULL, " +
	"created TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP)"

func (s *catalogueService) ensureRestockTable() error {
	s.restockSchema.mu.Lock()
	defer s.restockSchema.mu.Unlock()
	if s.restockSchema.ready {
		return nil
	}
	if _, err := s.db.Exec(createRestockTable); err != nil {
		s.logger.Log("database error", err)
		return ErrDBConnection
	}
	s.restockSchema.ready = true
	return nil
}

// Restock puts returned socks back into stock (part of a delivered order coming back), once per restockID:
// the id is recorded in stock_restock in the same transaction as the stock change, so a retry after a timeout
// restocks nothing more. A sock removed from the catalogue since is skipped, as in Release.
func (s *catalogueService) Restock(restockID string, items []StockItem) error {
	if !reservationIDPattern.MatchString(restockID) {
		return ErrInvalidStockRequest
	}
	merged, err := mergeItems(items)
	if err != nil {
		return err
	}
	if err := s.ensureRestockTable(); err != nil {
		return err
	}
	tx, err := s.db.Beginx()
	if err != nil {
		s.logger.Log("database error", err)
		return ErrDBConnection
	}
	stored, _ := json.Marshal(merged)
	if _, err := tx.Exec("INSERT INTO stock_restock (id, items) VALUES (?, ?)", restockID, string(stored)); err != nil {
		tx.Rollback()
		if mysqlErr, ok := err.(*mysql.MySQLError); ok && mysqlErr.Number == mysqlDuplicateEntry {
			return nil // already restocked: idempotent success
		}
		s.logger.Log("database error", err)
		return ErrDBConnection
	}
	for _, item := range merged {
		if _, err := tx.Exec("UPDATE sock SET count = count + ? WHERE sock_id = ?", item.Quantity, item.ID); err != nil {
			tx.Rollback()
			s.logger.Log("database error", err)
			return ErrDBConnection
		}
	}
	if err := tx.Commit(); err != nil {
		s.logger.Log("database error", err)
		return ErrDBConnection
	}
	return nil
}

// releaseItems is the legacy, item-based release for orders placed before reservation ids existed.
func (s *catalogueService) releaseItems(items []StockItem) error {
	merged, err := mergeItems(items)
	if err != nil {
		return err
	}
	tx, err := s.db.Beginx()
	if err != nil {
		s.logger.Log("database error", err)
		return ErrDBConnection
	}
	for _, item := range merged {
		res, err := tx.Exec("UPDATE sock SET count = count + ? WHERE sock_id = ?", item.Quantity, item.ID)
		if err != nil {
			tx.Rollback()
			s.logger.Log("database error", err)
			return ErrDBConnection
		}
		affected, err := res.RowsAffected()
		if err != nil {
			tx.Rollback()
			s.logger.Log("database error", err)
			return ErrDBConnection
		}
		if affected == 0 {
			tx.Rollback()
			return ErrNotFound
		}
	}
	if err := tx.Commit(); err != nil {
		s.logger.Log("database error", err)
		return ErrDBConnection
	}
	return nil
}
