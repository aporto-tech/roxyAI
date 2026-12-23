package dialogreceipt

import (
	"errors"
	"fmt"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

var attempts = []byte("attempts")
var expiry = []byte("expiry")
var errDuplicate = errors.New("attempt already claimed")

type ledger struct {
	path string
	mu   sync.Mutex
}

// Open per transaction so late stream teardown can commit after HTTP shutdown.
// A pending entry is never interpreted as a terminal result, even after restart.
func (l *ledger) transaction(write bool, fn func(*bolt.Tx) error) error {
	// Queue lookups behind completion writes instead of racing OS file locks.
	l.mu.Lock()
	defer l.mu.Unlock()
	db, err := bolt.Open(l.path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return err
	}
	if write {
		err = db.Update(fn)
	} else {
		err = db.View(fn)
	}
	return errors.Join(err, db.Close())
}

func (l *ledger) claim(id string, now time.Time) error {
	return l.transaction(true, func(tx *bolt.Tx) error {
		records, err := tx.CreateBucketIfNotExists(attempts)
		if err != nil {
			return err
		}
		if records.Get([]byte(id)) != nil {
			return errDuplicate
		}
		if index := tx.Bucket(expiry); index != nil {
			cursor := index.Cursor()
			cutoff := fmt.Sprintf("%020d", now.Add(-7*24*time.Hour).UnixMilli())
			for i := 0; i < 32; i++ {
				k, v := cursor.First()
				if k == nil || string(k) >= cutoff {
					break
				}
				if err := records.Delete(v); err != nil {
					return err
				}
				if err := cursor.Delete(); err != nil {
					return err
				}
			}
		}
		return records.Put([]byte(id), []byte("pending"))
	})
}

func (l *ledger) complete(id, proof string, at int64) error {
	return l.transaction(true, func(tx *bolt.Tx) error {
		records := tx.Bucket(attempts)
		if records == nil || string(records.Get([]byte(id))) != "pending" {
			return errors.New("no pending claim")
		}
		index, err := tx.CreateBucketIfNotExists(expiry)
		if err != nil {
			return err
		}
		if err := index.Put([]byte(fmt.Sprintf("%020d:%s", at, id)), []byte(id)); err != nil {
			return err
		}
		return records.Put([]byte(id), []byte(proof))
	})
}

func (l *ledger) read(id string) (string, error) {
	var value string
	err := l.transaction(false, func(tx *bolt.Tx) error {
		if records := tx.Bucket(attempts); records != nil {
			value = string(records.Get([]byte(id)))
		}
		return nil
	})
	return value, err
}
