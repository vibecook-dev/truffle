//! JSON command/event protocol types for Go sidecar communication.
//!
//! Commands are sent Rust -> Go via stdin (JSON lines).
//! Events are received Go -> Rust via stdout (JSON lines).
//!
//! These types match the wire format defined in `packages/sidecar-slim/main.go`.

use serde::{Deserialize, Serialize};

// ---------------------------------------------------------------------------
// Commands: Rust → Go sidecar (JSON lines on stdin)
// ---------------------------------------------------------------------------

/// Envelope for all commands sent to the Go sidecar.
#[derive(Clone, Serialize)]
pub(crate) struct SidecarCommand {
    pub command: &'static str,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub data: Option<serde_json::Value>,
}

/// Manual `Debug`: `data` can embed secrets (`tsnet:start` carries the auth
/// key and session token as a JSON value), so its contents are redacted.
impl std::fmt::Debug for SidecarCommand {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("SidecarCommand")
            .field("command", &self.command)
            .field("data", &self.data.as_ref().map(|_| "[REDACTED]"))
            .finish()
    }
}

/// Data payload for `tsnet:start`.
///
/// `Serialize` intentionally emits the real `auth_key` and `session_token` —
/// this is the wire payload the sidecar needs. Only `Debug` redacts.
#[derive(Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct StartCommandData {
    pub hostname: String,
    pub state_dir: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub auth_key: Option<String>,
    pub bridge_port: u16,
    pub session_token: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ephemeral: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tags: Option<Vec<String>>,
    /// Override the bridged-connection idle-reap deadline (seconds). Omitted
    /// when None so old sidecars ignore it (RFC 021 §6.5).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub idle_timeout_secs: Option<u64>,
    /// `Some(false)` stops tsnet's client-log upload (protocol 11). Omitted
    /// otherwise; an older sidecar would ignore it, so the provider asks the
    /// sidecar's version before sending it.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub client_log_upload: Option<bool>,
    /// The node's app tag for `Hostinfo.App` (protocol 12), `truffle:{app_id}`:
    /// peers admit this node by it rather than by the hostname prefix. Omitted
    /// when None; an older sidecar ignores the field, and the node is then
    /// recognised by its hostname alone.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub app: Option<String>,
    // NOTE: keep the manual Debug impl below in sync when adding fields.
}

/// Manual `Debug`: `auth_key` (tailnet credential) and `session_token`
/// (bridge auth secret) must never reach logs, so both are redacted.
impl std::fmt::Debug for StartCommandData {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("StartCommandData")
            .field("hostname", &self.hostname)
            .field("state_dir", &self.state_dir)
            .field("auth_key", &self.auth_key.as_ref().map(|_| "[REDACTED]"))
            .field("bridge_port", &self.bridge_port)
            .field("session_token", &"[REDACTED]")
            .field("ephemeral", &self.ephemeral)
            .field("tags", &self.tags)
            .field("idle_timeout_secs", &self.idle_timeout_secs)
            .field("client_log_upload", &self.client_log_upload)
            .field("app", &self.app)
            .finish()
    }
}

/// Data payload for a command that carries only a correlation id
/// (`tsnet:logout`, `tsnet:version`; protocol 11).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct RequestCommandData {
    pub request_id: String,
}

/// Data payload for `bridge:dial`.
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct DialCommandData {
    pub request_id: String,
    pub target: String,
    pub port: u16,
    /// Override TLS wrapping of the dial. Omitted when None so old sidecars fall
    /// back to their legacy port==443 behavior (RFC 021 §6.4).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tls: Option<bool>,
}

/// Data payload for `tsnet:listen`.
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ListenCommandData {
    pub port: u16,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tls: Option<bool>,
    /// Correlation id echoed on the terminal event (v4 sidecars; older ones
    /// ignore the field, which is why broker use is version-gated).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request_id: Option<String>,
}

/// Data payload for `tsnet:unlisten`.
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct UnlistenCommandData {
    pub port: u16,
}

/// Data payload for `tsnet:ping`.
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct PingCommandData {
    pub target: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ping_type: Option<String>,
    /// Correlation id echoed on `tsnet:pingResult` (P12; sidecars ≥ v2).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request_id: Option<String>,
}

/// Data payload for `tsnet:whois`.
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct WhoisCommandData {
    /// Tailnet IP or ip:port to look up.
    pub addr: String,
    /// Correlation id echoed on `tsnet:whoisResult` (all whois-capable
    /// sidecars echo it, so the broker path needs no extra gate).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request_id: Option<String>,
}

/// Data payload for `tsnet:watchPeers`.
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct WatchPeersCommandData {
    /// If true, also include non-truffle peers in events.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub include_all: Option<bool>,
}

/// Data payload for `tsnet:listenPacket`.
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ListenPacketCommandData {
    pub port: u16,
    pub relay_version: u8,
    /// Correlation id echoed on the terminal event (v4 sidecars).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request_id: Option<String>,
}

/// Data payload for `proxy:add`.
///
/// v2 fields (RFC 023) ride the same command; sidecars predating them
/// ignore unknown JSON fields, which is why the provider version-gates
/// v2-only requests instead of trusting the wire (§8.1).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ProxyAddCommandData {
    pub id: String,
    pub name: String,
    pub listen_port: u16,
    pub target_host: String,
    pub target_port: u16,
    pub target_scheme: String,
    /// TLS on the tailnet listener. Serialized always so a v2 sidecar never
    /// guesses; v1 sidecars ignore it (and are gated off `false`).
    pub tls: bool,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub allow_non_loopback: bool,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub funnel: bool,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub allow: Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub routes: Option<Vec<crate::network::ProxyRoute>>,
    /// Application capabilities forwarded as `Tailscale-App-Capabilities`
    /// (v9 sidecars; the provider gates it).
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub accept_app_caps: Vec<String>,
    /// Response headers set on every response of the serve (v13 sidecars,
    /// RFC 030; the provider gates it). Routes carry their own.
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub headers: Vec<crate::network::ProxyHeader>,
    /// Correlation id echoed on `proxy:added` / `proxy:error` (v4 sidecars).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request_id: Option<String>,
}

/// A v14 update always serializes `routes`, including an empty table.
#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ProxyUpdateCommandData<'a> {
    pub id: &'a str,
    pub request_id: String,
    #[serde(flatten)]
    pub update: crate::network::ProxyUpdate,
}

/// Data payload for `proxy:remove`.
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ProxyRemoveCommandData {
    pub id: String,
    /// Correlation id echoed on `proxy:removed` / `proxy:error` (v4 sidecars).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request_id: Option<String>,
}

/// Data payload for `proxy:list` (optional — pre-v4 callers send no data).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ProxyListCommandData {
    /// Correlation id echoed on the `proxy:list` result event (v4 sidecars).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request_id: Option<String>,
}

// RFC 026 egress commands (sidecar protocol 7). Every one carries a
// `requestId` the sidecar echoes on its answer, so replies route through the
// broker; the provider never sends one to an older sidecar.

/// Data payload for `tsnet:loopback` (RFC 026 E1).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct LoopbackCommandData {
    /// Ask for the LocalAPI credential as well; it crosses the bridge only
    /// on request. The sidecar's key is `localAPI`, not camelCase's
    /// `localApi`.
    #[serde(rename = "localAPI", skip_serializing_if = "std::ops::Not::not")]
    pub local_api: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request_id: Option<String>,
}

/// Data payload for `egress:add` (RFC 026 E2).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct EgressAddCommandData {
    pub id: String,
    /// `<peer-fqdn-or-tailnet-ip>:<port>`.
    pub target: String,
    /// The route's own owner-login glob.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub login: Option<String>,
    /// The node's RFC 025 `login_allow`. The gate lives in the core; the
    /// sidecar learns it here to re-check every connection.
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub node_login_allow: Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request_id: Option<String>,
}

/// Data payload for `egress:remove` (RFC 026 E2).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct EgressRemoveCommandData {
    pub id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request_id: Option<String>,
}

/// Data payload for `egress:list` (RFC 026 E2).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct EgressListCommandData {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request_id: Option<String>,
}

/// Data payload for `egress:proxy` (RFC 026 E3).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct EgressProxyCommandData {
    /// The node's RFC 025 `login_allow`, as on `egress:add`.
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub node_login_allow: Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request_id: Option<String>,
}

// ---------------------------------------------------------------------------
// Well-known command type strings
// ---------------------------------------------------------------------------

pub(crate) mod command_type {
    pub const START: &str = "tsnet:start";
    pub const STOP: &str = "tsnet:stop";
    pub const LOGOUT: &str = "tsnet:logout";
    pub const VERSION: &str = "tsnet:version";
    pub const GET_PEERS: &str = "tsnet:getPeers";
    pub const DIAL: &str = "bridge:dial";
    pub const LISTEN: &str = "tsnet:listen";
    pub const UNLISTEN: &str = "tsnet:unlisten";
    pub const PING: &str = "tsnet:ping";
    pub const WHOIS: &str = "tsnet:whois";
    pub const WATCH_PEERS: &str = "tsnet:watchPeers";
    pub const LISTEN_PACKET: &str = "tsnet:listenPacket";
    pub const PROXY_ADD: &str = "proxy:add";
    pub const FUNNEL_STATUS: &str = "funnel:status";
    pub const PROXY_UPDATE: &str = "proxy:update";
    pub const PROXY_REMOVE: &str = "proxy:remove";
    pub const PROXY_LIST: &str = "proxy:list";
    pub const LOOPBACK: &str = "tsnet:loopback";
    pub const EGRESS_ADD: &str = "egress:add";
    pub const EGRESS_REMOVE: &str = "egress:remove";
    pub const EGRESS_LIST: &str = "egress:list";
    pub const EGRESS_PROXY: &str = "egress:proxy";
}

// ---------------------------------------------------------------------------
// Events: Go sidecar → Rust (JSON lines on stdout)
// ---------------------------------------------------------------------------

/// Envelope for all events received from the Go sidecar.
#[derive(Debug, Clone, Deserialize)]
pub(crate) struct SidecarEvent {
    pub event: String,
    #[serde(default)]
    pub data: serde_json::Value,
}

// ---------------------------------------------------------------------------
// Well-known event type strings
// ---------------------------------------------------------------------------

pub(crate) mod event_type {
    pub const STARTED: &str = "tsnet:started";
    pub const STOPPED: &str = "tsnet:stopped";
    pub const STATUS: &str = "tsnet:status";
    pub const AUTH_REQUIRED: &str = "tsnet:authRequired";
    pub const NEEDS_APPROVAL: &str = "tsnet:needsApproval";
    pub const STATE_CHANGE: &str = "tsnet:stateChange";
    pub const LOGGED_OUT: &str = "tsnet:loggedOut";
    pub const VERSION_RESULT: &str = "tsnet:versionResult";
    pub const LOCK_STATUS: &str = "tsnet:lockStatus";
    pub const LOGGING_REQUIRED: &str = "tsnet:loggingRequired";
    pub const KEY_EXPIRING: &str = "tsnet:keyExpiring";
    pub const HEALTH_WARNING: &str = "tsnet:healthWarning";
    pub const PEERS: &str = "tsnet:peers";
    pub const DIAL_RESULT: &str = "bridge:dialResult";
    pub const ERROR: &str = "tsnet:error";
    pub const LISTENING: &str = "tsnet:listening";
    pub const UNLISTENED: &str = "tsnet:unlistened";
    pub const PING_RESULT: &str = "tsnet:pingResult";
    pub const WHOIS_RESULT: &str = "tsnet:whoisResult";
    pub const PEER_CHANGED: &str = "tsnet:peerChanged";
    pub const LISTENING_PACKET: &str = "tsnet:listeningPacket";
    pub const PROXY_ADDED: &str = "proxy:added";
    pub const FUNNEL_STATUS_RESULT: &str = "funnel:statusResult";
    pub const FUNNEL_CHANGED: &str = "funnel:changed";
    pub const PROXY_UPDATED: &str = "proxy:updated";
    pub const PROXY_REMOVED: &str = "proxy:removed";
    pub const PROXY_LIST_RESULT: &str = "proxy:list";
    pub const PROXY_ERROR: &str = "proxy:error";
    pub const LOOPBACK_RESULT: &str = "tsnet:loopbackResult";
    pub const EGRESS_ADDED: &str = "egress:added";
    pub const EGRESS_REMOVED: &str = "egress:removed";
    pub const EGRESS_LIST_RESULT: &str = "egress:list";
    pub const EGRESS_PROXY_RESULT: &str = "egress:proxyResult";
    pub const EGRESS_ERROR: &str = "egress:error";
}

// ---------------------------------------------------------------------------
// Event data payloads
// ---------------------------------------------------------------------------

/// Data from `tsnet:status` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct StatusEventData {
    pub state: String,
    #[serde(default)]
    pub hostname: String,
    #[serde(default)]
    pub dns_name: String,
    #[serde(default, alias = "tailscaleIP")]
    pub tailscale_ip: String,
    /// Tailscale stable node ID (e.g. "nv8m2uw7se11CNTRL").
    #[serde(default)]
    pub node_id: String,
    #[serde(default)]
    pub error: String,
    /// The node's OWN tailnet login (RFC 025 §3.3), resolved by the sidecar
    /// through the status `User` map. Absent below protocol 5 and on a node
    /// whose status carries no profile for our user id — `None`, never
    /// fabricated.
    #[serde(default)]
    pub login_name: Option<String>,
    /// Sidecar control-protocol version (RFC 023: `2` = proxy engine v2 +
    /// 443-free; RFC 025: `5` = `loginName` on peers and status). Absent on
    /// older sidecars → treated as v1; the provider rejects version-gated
    /// features rather than let them be silently ignored.
    #[serde(default)]
    pub protocol_version: Option<u32>,
    /// The coordination server the node uses (protocol 10): on every status
    /// from `starting` on. Absent on older sidecars.
    #[serde(default)]
    pub control_url: Option<String>,
    /// The node's own key expiry, RFC 3339 (protocol 10), on `running`
    /// statuses. From a protocol 10+ sidecar an absent value on a running
    /// status means key expiry is disabled; older sidecars never send it.
    #[serde(default)]
    pub key_expiry: Option<String>,
    /// The Tailscale release the sidecar embeds, e.g. `1.104.1` (protocol
    /// 11), on every status.
    #[serde(default)]
    pub tailscale_version: Option<String>,
    /// The version string the node reports to its control server (protocol
    /// 11).
    #[serde(default)]
    pub tailscale_version_long: Option<String>,
}

/// Data from `tsnet:versionResult` (protocol 11).
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct VersionResultEventData {
    pub protocol_version: u32,
    #[serde(default)]
    pub tailscale_version: Option<String>,
    #[serde(default)]
    pub tailscale_version_long: Option<String>,
}

/// Data from `tsnet:lockStatus` (protocol 11): Tailnet Lock is on for the
/// tailnet, and whether this node's key is signed.
#[derive(Debug, Clone, Copy, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct LockStatusEventData {
    pub enabled: bool,
    pub signed: bool,
}

/// Data from `tsnet:authRequired` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct AuthRequiredEventData {
    pub auth_url: String,
}

/// Data from `tsnet:stateChange` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct StateChangeEventData {
    pub state: String,
}

/// Data from `tsnet:keyExpiring` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct KeyExpiringEventData {
    pub expires_at: String,
}

/// Data from `tsnet:healthWarning` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct HealthWarningEventData {
    pub warnings: Vec<String>,
}

/// A peer as reported by the Go sidecar.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct SidecarPeer {
    pub id: String,
    pub hostname: String,
    pub dns_name: String,
    #[serde(rename = "tailscaleIPs")]
    pub tailscale_ips: Vec<String>,
    pub online: bool,
    #[serde(default)]
    pub os: String,
    #[serde(default)]
    pub cur_addr: String,
    #[serde(default)]
    pub peer_relay: String,
    #[serde(default)]
    pub active: bool,
    #[serde(default)]
    pub relay: String,
    #[serde(default)]
    pub last_seen: Option<String>,
    #[serde(default)]
    pub key_expiry: Option<String>,
    #[serde(default)]
    pub expired: bool,
    /// The peer owner's tailnet login (RFC 025 §3.3), from the sidecar's
    /// `ipnstate.Status.User[peer.UserID]`. `None` on a sidecar below
    /// protocol 5 and on a row whose owner the status did not name; a tagged
    /// node reports Tailscale's `tagged-devices` pseudo-login. A gated node
    /// admits no peer without one (`login_allowed` fails closed).
    #[serde(default)]
    pub login_name: Option<String>,
    /// The peer's `Hostinfo.App` as control relays it (protocol 12). A truffle
    /// node at protocol 12 announces `truffle:{app_id}`; `None` on an older
    /// sidecar and for a peer that announces no app. When present it decides
    /// app membership ([`super::provider::is_app_row`]); when absent the
    /// hostname prefix does.
    #[serde(default)]
    pub app: Option<String>,
}

/// Data from `tsnet:peers` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct PeersEventData {
    pub peers: Vec<SidecarPeer>,
}

/// Data from `bridge:dialResult` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct DialResultEventData {
    /// The dial's correlation id, echoed back. Correlation now happens at
    /// the JSON level in the reply broker, so nothing reads this field —
    /// it stays declared because it IS the wire contract (and the codec
    /// tests pin it).
    #[allow(dead_code)]
    pub request_id: String,
    pub success: bool,
    #[serde(default)]
    pub error: String,
}

/// Data from `tsnet:error` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ErrorEventData {
    pub code: String,
    pub message: String,
}

/// Data from `tsnet:listening` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ListeningEventData {
    pub port: u16,
}

/// Data from `tsnet:unlistened` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct UnlistenedEventData {
    pub port: u16,
}

/// Data from `tsnet:listeningPacket` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ListeningPacketEventData {
    /// The actual tsnet-bound port, including ephemeral assignments.
    pub port: u16,
    /// The local relay port that Rust should send/recv datagrams to/from.
    pub local_port: u16,
}

/// Data from `tsnet:pingResult` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct PingResultEventData {
    #[serde(default)]
    pub target: String,
    #[serde(default)]
    pub latency_ms: f64,
    #[serde(default)]
    pub direct: bool,
    #[serde(default)]
    pub peer_relay: String,
    #[serde(default)]
    pub relay: String,
    #[serde(default)]
    pub peer_addr: String,
    #[serde(default)]
    pub error: String,
}

/// Data from `tsnet:whoisResult` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct WhoisResultEventData {
    /// The queried address, echoed back. Correlation now happens at the
    /// JSON level in the reply broker, so nothing reads this field — it
    /// stays declared because it IS the wire contract (and the codec tests
    /// pin it).
    #[allow(dead_code)]
    #[serde(default)]
    pub addr: String,
    /// `None` with an empty `error` = the lookup found nothing: the address
    /// maps to no known tailnet node (anonymous — absent, not fabricated).
    #[serde(default)]
    pub identity: Option<crate::network::TailscalePeerIdentity>,
    #[serde(default)]
    pub error: String,
}

/// Data from `tsnet:peerChanged` event (from WatchIPNBus).
///
/// Represents a single peer change notification.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct PeerChangedEventData {
    /// "joined", "left", or "updated"
    pub change_type: String,
    /// The peer data (absent for "left" events).
    pub peer: Option<SidecarPeer>,
    /// Peer ID (always present, used for "left" events).
    pub peer_id: String,
}

/// Data from `proxy:added` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ProxyAddedEventData {
    pub id: String,
    pub listen_port: u16,
    pub url: String,
}

/// Data from `proxy:removed` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ProxyRemovedEventData {
    pub id: String,
}

/// Data from `proxy:list` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ProxyListEventData {
    pub proxies: Vec<ProxyInfoEventData>,
}

/// Per-proxy info in list response.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ProxyInfoEventData {
    #[serde(default)]
    pub funnel: bool,
    pub id: String,
    pub name: String,
    pub listen_port: u16,
    pub target_host: String,
    pub target_port: u16,
    pub target_scheme: String,
    pub url: String,
}

/// Data from `proxy:error` event.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ProxyErrorEventData {
    #[serde(default)]
    pub request_id: Option<String>,
    pub id: String,
    pub code: String,
    pub message: String,
}

/// Data from `tsnet:loopbackResult` (RFC 026 E1).
///
/// No derived `Debug`: both credentials are secrets, and this struct rides
/// the internal event broadcast, where an unexpected-reply error formats
/// events with `{:?}`.
#[derive(Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct LoopbackEventData {
    pub address: String,
    pub proxy_credential: String,
    #[serde(rename = "localAPICredential", default)]
    pub local_api_credential: Option<String>,
}

impl std::fmt::Debug for LoopbackEventData {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("LoopbackEventData")
            .field("address", &self.address)
            .field("proxy_credential", &"[REDACTED]")
            .field(
                "local_api_credential",
                &self.local_api_credential.as_ref().map(|_| "[REDACTED]"),
            )
            .finish()
    }
}

/// Data from `egress:added` (RFC 026 E2).
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct EgressAddedEventData {
    pub id: String,
    pub listen: String,
}

/// Data from `egress:removed` (RFC 026 E2).
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct EgressRemovedEventData {
    pub id: String,
}

/// One route of an `egress:list` event (RFC 026 E2).
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct EgressRouteEventData {
    pub id: String,
    pub target: String,
    pub listen: String,
    #[serde(default)]
    pub login: Option<String>,
}

/// Data from `egress:list` (RFC 026 E2).
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct EgressListEventData {
    #[serde(default)]
    pub routes: Vec<EgressRouteEventData>,
}

/// Data from `egress:proxyResult` (RFC 026 E3). No derived `Debug`: the
/// credential is a secret.
#[derive(Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct EgressProxyEventData {
    pub address: String,
    pub credential: String,
}

impl std::fmt::Debug for EgressProxyEventData {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("EgressProxyEventData")
            .field("address", &self.address)
            .field("credential", &"[REDACTED]")
            .finish()
    }
}

/// Data from `egress:error` (RFC 026): the failure terminal of
/// `egress:add` / `egress:remove` / `egress:proxy`, or — with an id and no
/// `requestId` — a route refusing or failing to dial an accepted connection.
#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct EgressErrorEventData {
    #[serde(default)]
    pub id: String,
    pub code: String,
    pub message: String,
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn serialize_start_command() {
        let data = StartCommandData {
            hostname: "my-node".to_string(),
            state_dir: "/tmp/tsnet".to_string(),
            auth_key: None,
            bridge_port: 12345,
            session_token: "aa".repeat(32),
            ephemeral: None,
            tags: None,
            idle_timeout_secs: None,
            client_log_upload: None,
            app: None,
        };
        let cmd = SidecarCommand {
            command: command_type::START,
            data: Some(serde_json::to_value(&data).unwrap()),
        };
        let json = serde_json::to_string(&cmd).unwrap();
        assert!(json.contains("\"command\":\"tsnet:start\""));
        assert!(json.contains("\"hostname\":\"my-node\""));
        assert!(json.contains("\"bridgePort\":12345"));
        // auth_key should be absent (None -> skip)
        assert!(!json.contains("authKey"));
        // idle_timeout_secs should be absent (None -> skip)
        assert!(!json.contains("idleTimeoutSecs"));
    }

    #[test]
    fn serialize_start_command_with_idle_timeout() {
        let data = StartCommandData {
            hostname: "my-node".to_string(),
            state_dir: "/tmp/tsnet".to_string(),
            auth_key: None,
            bridge_port: 12345,
            session_token: "aa".repeat(32),
            ephemeral: None,
            tags: None,
            idle_timeout_secs: Some(300),
            client_log_upload: None,
            app: None,
        };
        let json = serde_json::to_string(&data).unwrap();
        assert!(json.contains("\"idleTimeoutSecs\":300"));
    }

    #[test]
    fn debug_redacts_start_command_secrets() {
        let data = StartCommandData {
            hostname: "my-node".to_string(),
            state_dir: "/tmp/tsnet".to_string(),
            auth_key: Some("dummy-auth-SECRET123".to_string()),
            bridge_port: 12345,
            session_token: "deadbeef".repeat(8),
            ephemeral: None,
            tags: None,
            idle_timeout_secs: None,
            client_log_upload: None,
            app: None,
        };
        let dbg = format!("{data:?}");
        assert!(!dbg.contains("SECRET123"));
        assert!(!dbg.contains("deadbeef"));
        assert!(dbg.contains("[REDACTED]"));

        // Serialization must still carry the real values — that's the wire
        // payload the sidecar authenticates with.
        let json = serde_json::to_string(&data).unwrap();
        assert!(json.contains("dummy-auth-SECRET123"));
        assert!(json.contains("deadbeef"));

        // The command envelope embeds the payload as a JSON value; Debug on
        // the envelope must not leak it either.
        let cmd = SidecarCommand {
            command: command_type::START,
            data: Some(serde_json::to_value(&data).unwrap()),
        };
        let dbg = format!("{cmd:?}");
        assert!(!dbg.contains("SECRET123"));
        assert!(!dbg.contains("deadbeef"));
    }

    #[test]
    fn serialize_dial_command() {
        let data = DialCommandData {
            request_id: "req-123".to_string(),
            target: "peer.tailnet.ts.net".to_string(),
            port: 9417,
            tls: None,
        };
        let cmd = SidecarCommand {
            command: command_type::DIAL,
            data: Some(serde_json::to_value(&data).unwrap()),
        };
        let json = serde_json::to_string(&cmd).unwrap();
        assert!(json.contains("\"command\":\"bridge:dial\""));
        assert!(json.contains("\"requestId\":\"req-123\""));
        assert!(json.contains("\"port\":9417"));
        // tls should be absent (None -> skip)
        assert!(!json.contains("tls"));
    }

    #[test]
    fn serialize_dial_command_with_tls() {
        // Explicit tls=false must be present on the wire so the sidecar can
        // suppress its legacy port==443 auto-TLS behavior.
        let data = DialCommandData {
            request_id: "req-123".to_string(),
            target: "peer.tailnet.ts.net".to_string(),
            port: 443,
            tls: Some(false),
        };
        let json = serde_json::to_string(&data).unwrap();
        assert!(json.contains("\"tls\":false"));

        let data = DialCommandData {
            request_id: "req-124".to_string(),
            target: "peer.tailnet.ts.net".to_string(),
            port: 8080,
            tls: Some(true),
        };
        let json = serde_json::to_string(&data).unwrap();
        assert!(json.contains("\"tls\":true"));
    }

    #[test]
    fn serialize_listen_command() {
        let data = ListenCommandData {
            port: 8080,
            tls: None,
            request_id: None,
        };
        let cmd = SidecarCommand {
            command: command_type::LISTEN,
            data: Some(serde_json::to_value(&data).unwrap()),
        };
        let json = serde_json::to_string(&cmd).unwrap();
        assert!(json.contains("\"command\":\"tsnet:listen\""));
        assert!(json.contains("\"port\":8080"));
        assert!(!json.contains("tls"));
    }

    #[test]
    fn serialize_ping_command() {
        let data = PingCommandData {
            target: "100.64.0.2".to_string(),
            ping_type: Some("TSMP".to_string()),
            request_id: None,
        };
        let cmd = SidecarCommand {
            command: command_type::PING,
            data: Some(serde_json::to_value(&data).unwrap()),
        };
        let json = serde_json::to_string(&cmd).unwrap();
        assert!(json.contains("\"command\":\"tsnet:ping\""));
        assert!(json.contains("\"target\":\"100.64.0.2\""));
        assert!(json.contains("\"pingType\":\"TSMP\""));
    }

    #[test]
    fn serialize_watch_peers_command() {
        let data = WatchPeersCommandData { include_all: None };
        let cmd = SidecarCommand {
            command: command_type::WATCH_PEERS,
            data: Some(serde_json::to_value(&data).unwrap()),
        };
        let json = serde_json::to_string(&cmd).unwrap();
        assert!(json.contains("\"command\":\"tsnet:watchPeers\""));
    }

    #[test]
    fn deserialize_status_event() {
        let json = r#"{"event":"tsnet:status","data":{"state":"running","hostname":"my-node","dnsName":"my-node.tailnet.ts.net","tailscaleIP":"100.64.0.1"}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        assert_eq!(event.event, "tsnet:status");
        let data: StatusEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.state, "running");
        assert_eq!(data.hostname, "my-node");
        assert_eq!(data.tailscale_ip, "100.64.0.1");
    }

    #[test]
    fn deserialize_peers_event() {
        let json = r#"{"event":"tsnet:peers","data":{"peers":[{"id":"node123","hostname":"truffle-cli-abc","dnsName":"truffle-cli-abc.tailnet.ts.net","tailscaleIPs":["100.64.0.2"],"online":true,"os":"linux","curAddr":"192.168.1.5:41641","relay":"","lastSeen":"2026-03-24T10:00:00Z","keyExpiry":"2026-06-24T10:00:00Z","expired":false}]}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        assert_eq!(event.event, "tsnet:peers");
        let data: PeersEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.peers.len(), 1);
        assert_eq!(data.peers[0].id, "node123");
        assert_eq!(data.peers[0].hostname, "truffle-cli-abc");
        assert!(data.peers[0].online);
    }

    #[test]
    fn deserialize_dial_result_event() {
        let json = r#"{"event":"bridge:dialResult","data":{"requestId":"req-456","success":true}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: DialResultEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.request_id, "req-456");
        assert!(data.success);
        assert!(data.error.is_empty());
    }

    #[test]
    fn deserialize_dial_result_failure() {
        let json = r#"{"event":"bridge:dialResult","data":{"requestId":"req-789","success":false,"error":"connection refused"}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: DialResultEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.request_id, "req-789");
        assert!(!data.success);
        assert_eq!(data.error, "connection refused");
    }

    #[test]
    fn deserialize_ping_result_event() {
        let json = r#"{"event":"tsnet:pingResult","data":{"target":"100.64.0.2","latencyMs":12.5,"direct":true,"relay":"","peerAddr":"192.168.1.5:41641"}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: PingResultEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.target, "100.64.0.2");
        assert!((data.latency_ms - 12.5).abs() < f64::EPSILON);
        assert!(data.direct);
    }

    #[test]
    fn deserialize_peer_changed_event() {
        let json = r#"{"event":"tsnet:peerChanged","data":{"changeType":"joined","peerId":"node123","peer":{"id":"node123","hostname":"truffle-cli-abc","dnsName":"truffle-cli-abc.tailnet.ts.net","tailscaleIPs":["100.64.0.2"],"online":true}}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: PeerChangedEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.change_type, "joined");
        assert_eq!(data.peer_id, "node123");
        assert!(data.peer.is_some());
    }

    #[test]
    fn deserialize_peer_left_event() {
        let json =
            r#"{"event":"tsnet:peerChanged","data":{"changeType":"left","peerId":"node456"}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: PeerChangedEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.change_type, "left");
        assert_eq!(data.peer_id, "node456");
        assert!(data.peer.is_none());
    }

    #[test]
    fn deserialize_error_event() {
        let json =
            r#"{"event":"tsnet:error","data":{"code":"NOT_RUNNING","message":"node not running"}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: ErrorEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.code, "NOT_RUNNING");
        assert_eq!(data.message, "node not running");
    }

    #[test]
    fn deserialize_auth_required_event() {
        let json = r#"{"event":"tsnet:authRequired","data":{"authUrl":"https://login.tailscale.com/a/abc123"}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: AuthRequiredEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.auth_url, "https://login.tailscale.com/a/abc123");
    }

    #[test]
    fn deserialize_listening_event() {
        let json = r#"{"event":"tsnet:listening","data":{"port":8080}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: ListeningEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.port, 8080);
    }

    #[test]
    fn deserialize_health_warning_event() {
        let json = r#"{"event":"tsnet:healthWarning","data":{"warnings":["DNS is failing","MagicDNS not working"]}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: HealthWarningEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.warnings.len(), 2);
    }

    #[test]
    fn serialize_listen_packet_command() {
        let data = ListenPacketCommandData {
            relay_version: 6,
            port: 19420,
            request_id: None,
        };
        let cmd = SidecarCommand {
            command: command_type::LISTEN_PACKET,
            data: Some(serde_json::to_value(&data).unwrap()),
        };
        let json = serde_json::to_string(&cmd).unwrap();
        assert!(json.contains("\"command\":\"tsnet:listenPacket\""));
        assert!(json.contains("\"port\":19420"));
    }

    #[test]
    fn deserialize_listening_packet_event() {
        let json = r#"{"event":"tsnet:listeningPacket","data":{"port":19420,"localPort":54321}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        assert_eq!(event.event, "tsnet:listeningPacket");
        let data: ListeningPacketEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.port, 19420);
        assert_eq!(data.local_port, 54321);
    }

    #[test]
    fn serialize_proxy_add_command() {
        let data = ProxyAddCommandData {
            id: "dev-server".to_string(),
            name: "Dev Server".to_string(),
            listen_port: 3001,
            target_host: "localhost".to_string(),
            target_port: 3000,
            target_scheme: "http".to_string(),
            tls: true,
            allow_non_loopback: false,
            funnel: false,
            allow: vec![],
            routes: None,
            accept_app_caps: vec![],
            headers: vec![],
            request_id: None,
        };
        let cmd = SidecarCommand {
            command: command_type::PROXY_ADD,
            data: Some(serde_json::to_value(&data).unwrap()),
        };
        let json = serde_json::to_string(&cmd).unwrap();
        assert!(json.contains("\"command\":\"proxy:add\""));
        assert!(json.contains("\"listenPort\":3001"));
        assert!(json.contains("\"targetHost\":\"localhost\""));
        assert!(json.contains("\"targetPort\":3000"));
        // v1-shaped configs stay v1-shaped on the wire: tls is explicit,
        // the v2-only fields are omitted entirely.
        assert!(json.contains("\"tls\":true"));
        assert!(!json.contains("allowNonLoopback"));
        assert!(!json.contains("\"allow\""));
        assert!(!json.contains("\"routes\""));
        assert!(!json.contains("acceptAppCaps"));
        assert!(!json.contains("headers"));
    }

    #[test]
    fn serialize_proxy_add_command_v2_routes() {
        let data = ProxyAddCommandData {
            id: "web".to_string(),
            name: "web".to_string(),
            listen_port: 443,
            target_host: "localhost".to_string(),
            target_port: 0,
            target_scheme: "http".to_string(),
            tls: true,
            allow_non_loopback: false,
            funnel: false,
            allow: vec!["*@corp.com".to_string()],
            routes: Some(vec![
                crate::network::ProxyRoute {
                    prefix: "/api".to_string(),
                    target_url: Some("http://localhost:8000".to_string()),
                    dir: None,
                    fallback: None,
                    static_index_sha256: None,
                    vault_lease: None,
                    strip_prefix: true,
                    allow: vec!["ops@corp.com".to_string()],
                    headers: vec![crate::network::ProxyHeader {
                        name: "X-Frame-Options".to_string(),
                        value: "DENY".to_string(),
                    }],
                },
                crate::network::ProxyRoute {
                    prefix: "/".to_string(),
                    target_url: None,
                    dir: Some("/srv/public".to_string()),
                    fallback: Some("/index.html".to_string()),
                    static_index_sha256: None,
                    vault_lease: None,
                    strip_prefix: false,
                    allow: vec![],
                    headers: vec![],
                },
            ]),
            accept_app_caps: vec!["example.com/cap/media".to_string()],
            headers: vec![
                crate::network::ProxyHeader {
                    name: "Content-Security-Policy".to_string(),
                    value: "default-src 'self'".to_string(),
                },
                crate::network::ProxyHeader {
                    name: "Referrer-Policy".to_string(),
                    value: "no-referrer".to_string(),
                },
            ],
            request_id: None,
        };
        let json = serde_json::to_string(&data).unwrap();
        assert!(json.contains("\"acceptAppCaps\":[\"example.com/cap/media\"]"));
        assert!(json.contains("\"allow\":[\"*@corp.com\"]"));
        assert!(json.contains("\"prefix\":\"/api\""));
        assert!(json.contains("\"targetUrl\":\"http://localhost:8000\""));
        assert!(json.contains("\"stripPrefix\":true"));
        assert!(json.contains("\"dir\":\"/srv/public\""));
        assert!(json.contains("\"fallback\":\"/index.html\""));
        // Per-route empty allow and absent backends are omitted.
        assert!(!json.contains("\"targetUrl\":null"));

        // Protocol 13 (RFC 030): the serve's headers and each route's ride as
        // `[{name, value}]`, in order; a route without headers omits the key.
        let value: serde_json::Value = serde_json::from_str(&json).unwrap();
        assert_eq!(
            value["headers"],
            serde_json::json!([
                {"name": "Content-Security-Policy", "value": "default-src 'self'"},
                {"name": "Referrer-Policy", "value": "no-referrer"},
            ])
        );
        assert_eq!(
            value["routes"][0]["headers"],
            serde_json::json!([{"name": "X-Frame-Options", "value": "DENY"}])
        );
        assert!(value["routes"][1].get("headers").is_none());
    }

    #[test]
    fn proxy_route_headers_read_from_the_wire() {
        // The shape a binding hands the core (and the sidecar reads back): an
        // absent `headers` key is an empty list, never an error.
        let route: crate::network::ProxyRoute = serde_json::from_str(
            r#"{"prefix":"/","dir":"/srv","headers":[{"name":"X-Frame-Options","value":"DENY"}]}"#,
        )
        .unwrap();
        assert_eq!(
            route.headers,
            vec![crate::network::ProxyHeader {
                name: "X-Frame-Options".into(),
                value: "DENY".into(),
            }]
        );
        let bare: crate::network::ProxyRoute =
            serde_json::from_str(r#"{"prefix":"/","dir":"/srv"}"#).unwrap();
        assert!(bare.headers.is_empty());
    }

    #[test]
    fn status_event_parses_protocol_version() {
        let json = r#"{"event":"tsnet:status","data":{"state":"running","hostname":"h","dnsName":"h.t.ts.net","tailscaleIP":"100.64.0.1","protocolVersion":2}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: StatusEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.protocol_version, Some(2));

        // Older sidecars omit the field → None (v1), not an error.
        let legacy = r#"{"event":"tsnet:status","data":{"state":"running","hostname":"h","dnsName":"h.t.ts.net","tailscaleIP":"100.64.0.1"}}"#;
        let event: SidecarEvent = serde_json::from_str(legacy).unwrap();
        let data: StatusEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.protocol_version, None);
    }

    /// Protocol 10: every status carries the control URL, and running
    /// statuses the node's key expiry; older sidecars omit both.
    #[test]
    fn status_event_parses_control_url_and_key_expiry() {
        let json = r#"{"event":"tsnet:status","data":{"state":"running","hostname":"h","dnsName":"h.t.ts.net","tailscaleIP":"100.64.0.1","protocolVersion":10,"controlUrl":"https://hs.example.com","keyExpiry":"2026-06-24T10:00:00Z"}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: StatusEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.control_url.as_deref(), Some("https://hs.example.com"));
        assert_eq!(data.key_expiry.as_deref(), Some("2026-06-24T10:00:00Z"));

        let starting = r#"{"event":"tsnet:status","data":{"state":"starting","protocolVersion":10,"controlUrl":"https://controlplane.tailscale.com"}}"#;
        let event: SidecarEvent = serde_json::from_str(starting).unwrap();
        let data: StatusEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(
            data.control_url.as_deref(),
            Some("https://controlplane.tailscale.com")
        );
        assert_eq!(data.key_expiry, None);

        let legacy = r#"{"event":"tsnet:status","data":{"state":"running","hostname":"h","protocolVersion":9}}"#;
        let event: SidecarEvent = serde_json::from_str(legacy).unwrap();
        let data: StatusEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!((data.control_url, data.key_expiry), (None, None));
    }

    /// RFC 025 §4: the node's own login rides `tsnet:status`/`tsnet:started`
    /// as camelCase `loginName`, and a pre-protocol-5 sidecar that omits it
    /// parses to `None` rather than failing the event.
    #[test]
    fn status_event_parses_login_name() {
        let json = r#"{"event":"tsnet:status","data":{"state":"running","hostname":"h","dnsName":"h.t.ts.net","tailscaleIP":"100.64.0.1","loginName":"alice@example.com","protocolVersion":5}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: StatusEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.login_name.as_deref(), Some("alice@example.com"));
        assert_eq!(data.protocol_version, Some(5));

        // A sidecar below protocol 5 omits the key entirely.
        let legacy = r#"{"event":"tsnet:status","data":{"state":"running","hostname":"h","dnsName":"h.t.ts.net","tailscaleIP":"100.64.0.1","protocolVersion":4}}"#;
        let event: SidecarEvent = serde_json::from_str(legacy).unwrap();
        let data: StatusEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.login_name, None);
        assert_eq!(data.protocol_version, Some(4));
    }

    /// RFC 025 §4: `loginName` on a peer row, absent on a legacy sidecar and
    /// on a row whose owner the status did not name.
    #[test]
    fn event_peers_parses_login_name() {
        let json = r#"{"event":"tsnet:peers","data":{"peers":[
            {"id":"nodeA","hostname":"truffle-cli-abc","dnsName":"a.ts.net","tailscaleIPs":["100.64.0.2"],"online":true,"loginName":"alice@example.com"},
            {"id":"nodeB","hostname":"truffle-cli-def","dnsName":"b.ts.net","tailscaleIPs":["100.64.0.3"],"online":true},
            {"id":"nodeC","hostname":"truffle-cli-ghi","dnsName":"c.ts.net","tailscaleIPs":["100.64.0.4"],"online":true,"loginName":"tagged-devices"}
        ]}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: PeersEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(
            data.peers[0].login_name.as_deref(),
            Some("alice@example.com")
        );
        assert_eq!(data.peers[1].login_name, None);
        // A tagged node's pseudo-login passes through verbatim.
        assert_eq!(data.peers[2].login_name.as_deref(), Some("tagged-devices"));
    }

    #[test]
    fn serialize_proxy_remove_command() {
        let data = ProxyRemoveCommandData {
            id: "dev-server".to_string(),
            request_id: None,
        };
        let cmd = SidecarCommand {
            command: command_type::PROXY_REMOVE,
            data: Some(serde_json::to_value(&data).unwrap()),
        };
        let json = serde_json::to_string(&cmd).unwrap();
        assert!(json.contains("\"command\":\"proxy:remove\""));
        assert!(json.contains("\"id\":\"dev-server\""));
    }

    #[test]
    fn deserialize_proxy_added_event() {
        let json = r#"{"event":"proxy:added","data":{"id":"dev-server","listenPort":3001,"url":"https://myhost.ts.net:3001"}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        assert_eq!(event.event, "proxy:added");
        let data: ProxyAddedEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.id, "dev-server");
        assert_eq!(data.listen_port, 3001);
        assert_eq!(data.url, "https://myhost.ts.net:3001");
    }

    #[test]
    fn empty_proxy_update_preserves_its_routes_and_request_id() {
        let command = ProxyUpdateCommandData {
            id: "app",
            request_id: "r".into(),
            update: Default::default(),
        };
        assert_eq!(
            serde_json::to_value(command).unwrap(),
            serde_json::json!({"id":"app","requestId":"r","routes":[]})
        );
    }

    #[test]
    fn deserialize_proxy_removed_event() {
        let json = r#"{"event":"proxy:removed","data":{"id":"dev-server"}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: ProxyRemovedEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.id, "dev-server");
    }

    #[test]
    fn deserialize_proxy_error_event() {
        let json = r#"{"event":"proxy:error","data":{"id":"dev-server","code":"CONNECTION_REFUSED","message":"target localhost:3000 not reachable"}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: ProxyErrorEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.id, "dev-server");
        assert_eq!(data.code, "CONNECTION_REFUSED");
    }

    #[test]
    fn deserialize_proxy_list_event() {
        let json = r#"{"event":"proxy:list","data":{"proxies":[{"id":"dev-server","name":"Dev Server","listenPort":3001,"targetHost":"localhost","targetPort":3000,"targetScheme":"http","url":"https://myhost.ts.net:3001"}]}}"#;
        let event: SidecarEvent = serde_json::from_str(json).unwrap();
        let data: ProxyListEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(data.proxies.len(), 1);
        assert_eq!(data.proxies[0].id, "dev-server");
        assert_eq!(data.proxies[0].listen_port, 3001);
    }

    // ── RFC 026 egress wire. The event literals below are the shapes the Go
    // sidecar's TestEgressWireShapes pins, so both planes parse one wire.

    fn command_json<T: Serialize>(command: &'static str, data: &T) -> serde_json::Value {
        let cmd = SidecarCommand {
            command,
            data: Some(serde_json::to_value(data).unwrap()),
        };
        serde_json::to_value(&cmd).unwrap()
    }

    #[test]
    fn serialize_loopback_command() {
        let asked = command_json(
            command_type::LOOPBACK,
            &LoopbackCommandData {
                local_api: true,
                request_id: Some("r1".into()),
            },
        );
        assert_eq!(
            asked,
            serde_json::json!({"command": "tsnet:loopback", "data": {"localAPI": true, "requestId": "r1"}})
        );
        // Not asked: the key is absent, not false.
        let plain = command_json(
            command_type::LOOPBACK,
            &LoopbackCommandData {
                local_api: false,
                request_id: Some("r2".into()),
            },
        );
        assert_eq!(plain["data"], serde_json::json!({"requestId": "r2"}));
    }

    #[test]
    fn serialize_egress_commands() {
        let gated = command_json(
            command_type::EGRESS_ADD,
            &EgressAddCommandData {
                id: "cell".into(),
                target: "beta.tail-scale.ts.net:9417".into(),
                login: Some("bob@*".into()),
                node_login_allow: vec!["*@example.com".into()],
                request_id: Some("r1".into()),
            },
        );
        assert_eq!(
            gated,
            serde_json::json!({"command": "egress:add", "data": {
                "id": "cell", "target": "beta.tail-scale.ts.net:9417", "login": "bob@*",
                "nodeLoginAllow": ["*@example.com"], "requestId": "r1"
            }})
        );
        let ungated = command_json(
            command_type::EGRESS_ADD,
            &EgressAddCommandData {
                id: "cell".into(),
                target: "100.64.0.2:9417".into(),
                login: None,
                node_login_allow: Vec::new(),
                request_id: None,
            },
        );
        assert_eq!(
            ungated["data"],
            serde_json::json!({"id": "cell", "target": "100.64.0.2:9417"})
        );

        assert_eq!(
            command_json(
                command_type::EGRESS_REMOVE,
                &EgressRemoveCommandData {
                    id: "cell".into(),
                    request_id: Some("r2".into()),
                },
            ),
            serde_json::json!({"command": "egress:remove", "data": {"id": "cell", "requestId": "r2"}})
        );
        assert_eq!(
            command_json(
                command_type::EGRESS_LIST,
                &EgressListCommandData {
                    request_id: Some("r3".into()),
                },
            ),
            serde_json::json!({"command": "egress:list", "data": {"requestId": "r3"}})
        );
        assert_eq!(
            command_json(
                command_type::EGRESS_PROXY,
                &EgressProxyCommandData {
                    node_login_allow: vec!["*@example.com".into()],
                    request_id: Some("r4".into()),
                },
            ),
            serde_json::json!({"command": "egress:proxy", "data": {"nodeLoginAllow": ["*@example.com"], "requestId": "r4"}})
        );
    }

    #[test]
    fn deserialize_egress_events() {
        let event: SidecarEvent = serde_json::from_str(
            r#"{"event":"tsnet:loopbackResult","data":{"address":"127.0.0.1:1","proxyCredential":"p","requestId":"r"}}"#,
        )
        .unwrap();
        assert_eq!(event.event, event_type::LOOPBACK_RESULT);
        let plain: LoopbackEventData = serde_json::from_value(event.data).unwrap();
        assert_eq!(plain.address, "127.0.0.1:1");
        assert_eq!(plain.proxy_credential, "p");
        assert_eq!(plain.local_api_credential, None);
        let asked: LoopbackEventData = serde_json::from_str(
            r#"{"address":"127.0.0.1:1","proxyCredential":"p","localAPICredential":"l"}"#,
        )
        .unwrap();
        assert_eq!(asked.local_api_credential.as_deref(), Some("l"));

        let added: EgressAddedEventData =
            serde_json::from_str(r#"{"id":"a","listen":"127.0.0.1:2","requestId":"r"}"#).unwrap();
        assert_eq!(
            (added.id.as_str(), added.listen.as_str()),
            ("a", "127.0.0.1:2")
        );

        let empty: EgressListEventData = serde_json::from_str(r#"{"routes":[]}"#).unwrap();
        assert!(empty.routes.is_empty());
        let list: EgressListEventData = serde_json::from_str(
            r#"{"routes":[{"id":"a","target":"t:1","listen":"127.0.0.1:2"},{"id":"b","target":"u:2","listen":"127.0.0.1:3","login":"bob@*"}]}"#,
        )
        .unwrap();
        assert_eq!(list.routes.len(), 2);
        assert_eq!(list.routes[0].login, None);
        assert_eq!(list.routes[1].login.as_deref(), Some("bob@*"));

        let proxy: EgressProxyEventData =
            serde_json::from_str(r#"{"address":"127.0.0.1:3","credential":"c","requestId":"r"}"#)
                .unwrap();
        assert_eq!(
            (proxy.address.as_str(), proxy.credential.as_str()),
            ("127.0.0.1:3", "c")
        );

        let runtime: EgressErrorEventData =
            serde_json::from_str(r#"{"id":"a","code":"LOGIN_REFUSED","message":"m"}"#).unwrap();
        assert_eq!(
            (runtime.id.as_str(), runtime.code.as_str()),
            ("a", "LOGIN_REFUSED")
        );
        let terminal: EgressErrorEventData = serde_json::from_str(
            r#"{"code":"NOT_RUNNING","message":"node not running","requestId":"e"}"#,
        )
        .unwrap();
        assert_eq!(terminal.id, "");
    }

    #[test]
    fn debug_redacts_egress_credentials() {
        let loopback = LoopbackEventData {
            address: "127.0.0.1:1".into(),
            proxy_credential: "PROXY-SECRET".into(),
            local_api_credential: Some("LOCALAPI-SECRET".into()),
        };
        let proxy = EgressProxyEventData {
            address: "127.0.0.1:2".into(),
            credential: "CONNECT-SECRET".into(),
        };
        let dbg = format!("{loopback:?} {proxy:?}");
        for secret in ["PROXY-SECRET", "LOCALAPI-SECRET", "CONNECT-SECRET"] {
            assert!(!dbg.contains(secret), "{secret} leaked: {dbg}");
        }
        assert!(dbg.contains("127.0.0.1:1") && dbg.contains("127.0.0.1:2"));
    }
}
