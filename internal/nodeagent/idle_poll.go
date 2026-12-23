package nodeagent

import (
	"math/rand/v2"
	"time"
)

func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	band := int64(d) / 5
	if band <= 0 {
		return d
	}
	delta := rand.Int64N(2*band+1) - band
	return d + time.Duration(delta)
}
