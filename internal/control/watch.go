package control

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"reflect"
	"time"
)

// A subscriber only sees the latest snapshot. A slow subscriber can delay its
// own stream up to the write deadline without backpressuring the supervisor.
func (a *api) watch(w http.ResponseWriter, r *http.Request, conn net.Conn) {
	_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	select {
	case a.watchers <- struct{}{}:
		defer func() { <-a.watchers }()
	default:
		writeError(w, http.StatusServiceUnavailable, errors.New("too many status streams; try again"))
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	encode := json.NewEncoder(w)
	flush := w.(http.Flusher)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	var last []View
	var sent time.Time
	for {
		views := a.views()
		now := time.Now()
		changed := !reflect.DeepEqual(views, last)
		if changed || now.Sub(sent) >= 2*time.Second {
			if err := conn.SetWriteDeadline(now.Add(3 * time.Second)); err != nil {
				return
			}
			if changed {
				if err := encode.Encode(views); err != nil {
					return
				}
				last = views
			} else if _, err := io.WriteString(w, "null\n"); err != nil {
				return
			}
			flush.Flush()
			sent = now
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
	}
}
