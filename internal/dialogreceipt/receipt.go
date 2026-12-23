package dialogreceipt

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

type contextKey struct{}

type lifecycle struct {
	mu     sync.Mutex
	refs   int
	finish func()
}

func Inherit(parent, request context.Context) context.Context {
	if l, ok := request.Value(contextKey{}).(*lifecycle); ok {
		return context.WithValue(parent, contextKey{}, l)
	}
	return parent
}

// Hold registers work before starting it. After the last reference is gone,
// delayed retries must fail instead of reopening a receipted execution.
func Hold(ctx context.Context) (func(), bool) {
	if ctx == nil {
		return nil, true
	}
	l, _ := ctx.Value(contextKey{}).(*lifecycle)
	if l == nil {
		return nil, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.refs == 0 {
		return nil, false
	}
	l.refs++
	return l.release, true
}

func (l *lifecycle) release() {
	l.mu.Lock()
	l.refs--
	done := l.refs == 0
	l.mu.Unlock()
	if done {
		l.finish()
	}
}

// Strip credentials before request logging and header forwarding.
func Capture(c *gin.Context) {
	if values := c.Request.Header.Values(Header); len(values) > 0 {
		c.Set(Header, values)
		c.Request.Header.Del(Header)
	}
	c.Next()
}

func Middleware() gin.HandlerFunc {
	channel, _ := strconv.Atoi(os.Getenv("CPA_GEMINI_RECEIPT_CHANNEL"))
	key := Key(channel)
	db := ledger{path: os.Getenv("CPA_GEMINI_RECEIPT_DB")}
	return func(c *gin.Context) {
		req := c.Request
		lookup := req.Method == http.MethodGet && req.URL.Path == Path
		raw, _ := c.Get(Header)
		values, _ := raw.([]string)
		req.Header.Del(Header)
		if !lookup && len(values) == 0 {
			c.Next()
			return
		}
		if len(values) != 1 || channel <= 0 || len(key) < 32 || db.path == "" {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		purpose := req.Method + " " + req.URL.Path
		a, deadline, ok := Verify(values[0], key, purpose)
		if !ok || a.Channel != channel || !Fresh(deadline, time.Now()) {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		id := strconv.Itoa(a.Channel) + ":" + a.ID
		if lookup {
			c.Header("Cache-Control", "no-store")
			value, err := db.read(id)
			switch {
			case err != nil:
				c.AbortWithStatus(http.StatusServiceUnavailable)
			case value == "":
				c.AbortWithStatus(http.StatusNotFound)
			case value == "pending":
				c.AbortWithStatus(http.StatusAccepted)
			default:
				c.Data(http.StatusOK, "text/plain", []byte(value))
				c.Abort()
			}
			return
		}
		switch purpose {
		case "POST /v1/chat/completions", "POST /v1/responses", "POST /v1/messages":
		default:
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		if err := db.claim(id, time.Now()); err != nil {
			if errors.Is(err, errDuplicate) {
				c.AbortWithStatus(http.StatusConflict)
			} else {
				c.AbortWithStatus(http.StatusServiceUnavailable)
			}
			return
		}
		l := &lifecycle{refs: 1, finish: func() {
			at := time.Now().UnixMilli()
			proof := a.Sign(key, "finished", at)
			for i := 0; i < 3; i++ {
				if db.complete(id, proof, at) == nil {
					return
				}
			}
			log.WithField("channel", channel).Error("dialog completion requires reconciliation")
		}}
		c.Request = req.WithContext(context.WithValue(req.Context(), contextKey{}, l))
		defer l.release()
		c.Next()
	}
}
