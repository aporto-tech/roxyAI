// Package dialogreceipt authenticates private gateway-to-proxy dialog receipts.
package dialogreceipt

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const Header = "X-Aporto-Dialog-Attempt"
const Path = "/v1/aporto/dialog-receipt"

type Attempt struct {
	Channel int
	ID      string
}

func Key(channel int) string {
	return os.Getenv("CPA_GEMINI_RECEIPT_SECRET_" + strconv.Itoa(channel))
}

// Separate domains prevent a dispatch token from being replayed as a completion.
func (a Attempt) Sign(key, purpose string, at int64) string {
	data := strconv.Itoa(a.Channel) + "." + a.ID + "." + strconv.FormatInt(at, 10)
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte("aporto-dialog-v1\n" + purpose + "\n" + data))
	return data + "." + hex.EncodeToString(mac.Sum(nil))
}

func Verify(value, key, purpose string) (Attempt, int64, bool) {
	fields := strings.Split(value, ".")
	if len(key) < 32 || len(fields) != 4 {
		return Attempt{}, 0, false
	}
	channel, err := strconv.Atoi(fields[0])
	if err != nil || channel <= 0 || len(fields[1]) != 36 || uuid.Validate(fields[1]) != nil {
		return Attempt{}, 0, false
	}
	at, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || at <= 0 {
		return Attempt{}, 0, false
	}
	a := Attempt{Channel: channel, ID: fields[1]}
	return a, at, hmac.Equal([]byte(value), []byte(a.Sign(key, purpose, at)))
}

func Fresh(deadline int64, now time.Time) bool {
	return deadline > now.UnixMilli() && deadline <= now.Add(2*time.Minute).UnixMilli()
}
