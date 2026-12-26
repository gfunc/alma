package wecom

import "time"

// TestTune sets one of the service's timings, for a test in another
// package (one in this one sets the field); call it before ApplySettings.
func (s *Service) TestTune(knob string, v time.Duration) {
	switch knob {
	case "heartbeat":
		s.heartbeatEvery = v
	case "ackTimeout":
		s.ackTimeout = v
	case "streamEvery":
		s.streamEvery = v
	case "streamMaxAge":
		s.streamMaxAge = v
	}
}
