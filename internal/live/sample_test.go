package live

import (
	"time"

	"github.com/pion/webrtc/v4/pkg/media"
)

func mediaSample(b []byte) media.Sample {
	return media.Sample{Data: b, Duration: 20 * time.Millisecond}
}
