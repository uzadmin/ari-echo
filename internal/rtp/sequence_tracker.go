package rtp

import (
	"log"
	"sync"
)

// SequenceTracker tracks sequence numbers for packet loss detection
type SequenceTracker struct {
	lastOutgoingSeq uint16
	lastIncomingSeq uint16
	outgoingCount   uint32
	incomingCount   uint32
	droppedCount    uint32
	mu              sync.RWMutex
}

// NewSequenceTracker creates a new SequenceTracker
func NewSequenceTracker() *SequenceTracker {
	return &SequenceTracker{}
}

// TrackOutgoing tracks outgoing packet sequence numbers
func (s *SequenceTracker) TrackOutgoing(seq uint16) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.lastOutgoingSeq = seq
	s.outgoingCount++
}

// TrackIncoming tracks incoming packet sequence numbers and detects drops
func (s *SequenceTracker) TrackIncoming(seq uint16) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.incomingCount++

	// Detect packet drops by checking sequence number gaps
	if s.lastIncomingSeq != 0 {
		expectedSeq := s.lastIncomingSeq + 1
		if seq != expectedSeq {
			// Handle sequence number wraparound
			var dropped uint32
			if seq < s.lastIncomingSeq {
				// Wraparound occurred (e.g., from 65535 to 0)
				// Calculate packets dropped during wraparound:
				// Dropped = (65535 - lastIncomingSeq) + seq
				dropped = (uint32(0xFFFF) - uint32(s.lastIncomingSeq)) + uint32(seq)
			} else {
				// Normal gap
				dropped = uint32(seq) - uint32(s.lastIncomingSeq) - 1
			}

			// Add debug logging to understand what's happening
			if dropped > 100 {
				log.Printf("DEBUG: Large sequence gap detected: last=%d, current=%d, dropped=%d",
					s.lastIncomingSeq, seq, dropped)
			}

			// Add a sanity check to prevent extremely large drop counts
			// This can happen with test traffic or out-of-order packets
			if dropped > 1000 {
				// If we're seeing a huge gap, it's likely due to test traffic or
				// packets arriving out of order. Don't count these as dropped packets
				// to prevent skewing the metrics.
				log.Printf("WARN: Very large sequence gap (%d) detected between %d and %d, ignoring for metrics",
					dropped, s.lastIncomingSeq, seq)
				dropped = 0
			}

			s.droppedCount += dropped
			s.lastIncomingSeq = seq
			return dropped // Return only the newly detected drops
		}
	}

	s.lastIncomingSeq = seq
	return 0 // No drops detected
}

// GetStats returns tracking statistics
func (s *SequenceTracker) GetStats() (outgoing, incoming, dropped uint32) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.outgoingCount, s.incomingCount, s.droppedCount
}
