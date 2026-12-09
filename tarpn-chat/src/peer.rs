use std::time::{Duration, Instant};
use tracing::info;

use crate::session::{SessionId, L4_MAX_RETRIES};

/// Minimum backoff for peer connection retry
pub const PEER_MIN_BACKOFF: Duration = Duration::from_secs(5);
/// Maximum backoff for peer connection retry (10 minutes)
pub const PEER_MAX_BACKOFF: Duration = Duration::from_secs(600);
/// How long to wait for a CACK before abandoning a connection attempt.
///
/// The L4 session resends the CREQ every T1 and gives up itself after
/// T1 * (L4_MAX_RETRIES + 1) - 6 minutes with TARPN's T1 of 120s - which is
/// what normally ends a failed attempt. This is only a backstop in case that
/// never surfaces, so it allows one T1 more. It must never be shorter than the
/// L4 layer's own retries, or it cuts off a CACK still on its way over a slow
/// link.
pub fn connect_timeout(t1: Duration) -> Duration {
    t1 * (u32::from(L4_MAX_RETRIES) + 2)
}

/// How long to wait for the chat handshake once the L4 session is up.
///
/// The handshake is one round trip - our *RTL out, the remote's OK back - and
/// on these links either leg can need every L4 retransmission before it gets
/// through: up to T1 * (L4_MAX_RETRIES + 1) each way, with AX.25 retries on
/// every RF hop folded into each of those. So allow two full L4 retry
/// envelopes. With TARPN's T1 of 120s that is 12 minutes.
///
/// It is deliberately longer than anything below it, so a slow but working
/// link is never given up here first: if the L4 layer abandons a frame, the
/// session drops and the attempt fails on that, with the real reason. This
/// only catches a remote that keeps the session open and never answers.
pub fn handshake_timeout(t1: Duration) -> Duration {
    t1 * 2 * (u32::from(L4_MAX_RETRIES) + 1)
}

/// Peer connection phases
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PeerPhase {
    /// Not connected, can retry after next_retry time
    Idle,
    /// CREQ sent, waiting for CACK (L4 connecting)
    Connecting,
    /// L4 connected, waiting for chat handshake to complete
    Handshaking,
    /// Chat handshake complete, fully connected
    Connected,
}

/// Tracks connection state for a single peer
pub struct PeerConnectionState {
    /// Peer's callsign
    pub call: String,
    /// When to next attempt connection
    pub next_retry: Instant,
    /// Current backoff duration
    pub backoff: Duration,
    /// Current connection phase
    pub phase: PeerPhase,
    /// When we sent the last CREQ (to detect CACK timeout)
    pub last_connect_attempt: Option<Instant>,
    /// Session ID for current connection attempt (to clean up on timeout)
    pub session_id: Option<SessionId>,
    /// When the L4 session came up and the chat handshake began
    pub handshake_started: Option<Instant>,
}

impl PeerConnectionState {
    pub fn new(call: String) -> Self {
        Self {
            call,
            next_retry: Instant::now(), // Try immediately
            backoff: PEER_MIN_BACKOFF,
            phase: PeerPhase::Idle,
            last_connect_attempt: None,
            session_id: None,
            handshake_started: None,
        }
    }

    /// Mark that we've started a connection attempt (CREQ sent)
    pub fn start_connect(&mut self, session_id: SessionId) {
        self.phase = PeerPhase::Connecting;
        self.last_connect_attempt = Some(Instant::now());
        self.session_id = Some(session_id);
    }

    /// Mark L4 as connected, now waiting for chat handshake
    pub fn l4_connected(&mut self) {
        self.phase = PeerPhase::Handshaking;
        self.handshake_started = Some(Instant::now());
        // Keep last_connect_attempt for overall timeout tracking
    }

    /// Mark chat handshake as complete - reset backoff
    pub fn handshake_complete(&mut self) {
        self.phase = PeerPhase::Connected;
        self.last_connect_attempt = None;
        self.handshake_started = None;
        self.session_id = None; // Clear - session is now managed normally
        self.backoff = PEER_MIN_BACKOFF;
        info!(
            peer = %self.call,
            "Peer connection fully established, backoff reset"
        );
    }

    /// Mark connection attempt as failed - increase backoff
    /// Returns the session_id if one was being tracked (for cleanup)
    pub fn failed(&mut self, reason: &str) -> Option<SessionId> {
        self.phase = PeerPhase::Idle;
        self.last_connect_attempt = None;
        self.handshake_started = None;
        let session_id = self.session_id.take(); // Take and clear
        // Exponential backoff with max
        self.backoff = (self.backoff * 2).min(PEER_MAX_BACKOFF);
        self.next_retry = Instant::now() + self.backoff;
        info!(
            peer = %self.call,
            reason = %reason,
            backoff_secs = self.backoff.as_secs(),
            "Peer connection failed, backing off"
        );
        session_id
    }

    /// Mark as disconnected (after successful connection) - use backoff
    pub fn disconnected(&mut self) {
        self.phase = PeerPhase::Idle;
        self.last_connect_attempt = None;
        self.handshake_started = None;
        self.session_id = None;
        // Use current backoff (don't increase for normal disconnects)
        self.next_retry = Instant::now() + self.backoff;
        info!(
            peer = %self.call,
            backoff_secs = self.backoff.as_secs(),
            "Peer disconnected, will retry"
        );
    }

    /// Check if CREQ has gone unanswered for longer than `timeout`
    pub fn has_timed_out(&self, timeout: Duration) -> bool {
        if let Some(attempt) = self.last_connect_attempt {
            self.phase == PeerPhase::Connecting && attempt.elapsed() > timeout
        } else {
            false
        }
    }

    /// Check if the chat handshake has gone unanswered for longer than `timeout`
    pub fn handshake_timed_out(&self, timeout: Duration) -> bool {
        self.phase == PeerPhase::Handshaking
            && self
                .handshake_started
                .map_or(false, |started| started.elapsed() > timeout)
    }

    /// Check if ready to retry
    pub fn ready_to_connect(&self) -> bool {
        self.phase == PeerPhase::Idle && Instant::now() >= self.next_retry
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn handshake_timeout_outlasts_l4_retries_both_ways() {
        let t1 = Duration::from_secs(120);
        let one_way = t1 * (u32::from(L4_MAX_RETRIES) + 1);
        assert_eq!(handshake_timeout(t1), Duration::from_secs(720));
        assert!(handshake_timeout(t1) >= one_way * 2);
    }

    #[test]
    fn connect_timeout_outlasts_l4_creq_retries() {
        let t1 = Duration::from_secs(120);
        let l4_gives_up = t1 * (u32::from(L4_MAX_RETRIES) + 1);
        assert_eq!(connect_timeout(t1), Duration::from_secs(480));
        assert!(connect_timeout(t1) > l4_gives_up);
    }

    #[test]
    fn handshake_timer_runs_only_while_handshaking() {
        let mut peer = PeerConnectionState::new("TEST5-9".to_string());
        assert!(!peer.handshake_timed_out(Duration::ZERO));

        peer.start_connect(SessionId::new(1, 1));
        assert!(!peer.handshake_timed_out(Duration::ZERO), "not while still connecting");

        peer.l4_connected();
        std::thread::sleep(Duration::from_millis(5));
        assert!(peer.handshake_timed_out(Duration::ZERO));
        assert!(!peer.handshake_timed_out(Duration::from_secs(720)));

        peer.handshake_complete();
        assert!(!peer.handshake_timed_out(Duration::ZERO), "not once linked");
    }

    #[test]
    fn failing_clears_the_handshake_timer() {
        let mut peer = PeerConnectionState::new("TEST5-9".to_string());
        peer.start_connect(SessionId::new(1, 1));
        peer.l4_connected();
        assert_eq!(peer.failed("test"), Some(SessionId::new(1, 1)));
        assert!(peer.handshake_started.is_none());
        assert!(!peer.handshake_timed_out(Duration::ZERO));
    }
}
