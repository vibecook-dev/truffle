//! Reverse proxy subsystem.
//!
//! Exposes local HTTP/HTTPS ports to the Tailscale mesh network.
//! The Go sidecar handles the actual HTTP reverse proxying (TLS listener,
//! `httputil.ReverseProxy`, WebSocket hijack). This module provides the
//! Rust API surface and mesh discovery.

pub mod discovery;
pub mod types;

use std::collections::{HashMap, HashSet};
use std::sync::{Arc, Mutex, Weak};
use tokio::sync::broadcast;

pub use types::*;

use crate::network::{NetworkProvider, ProxyAddParams};
use crate::node::{Node, NodeError};

/// Internal state for the proxy subsystem, stored in [`Node`].
///
/// Runtime sidecar errors (`SERVE_ERROR`, `CONNECTION_REFUSED`, …) reach
/// `event_tx` through a node-scoped forwarding task that subscribes to the
/// provider's [`proxy_runtime_errors`](crate::network::NetworkProvider::proxy_runtime_errors)
/// stream (RFC 023 G5 fix) — see `Node::spawn_proxy_error_forwarder`.
pub(crate) struct ProxyState {
    /// Broadcast channel for proxy lifecycle events.
    pub(crate) event_tx: broadcast::Sender<ProxyEvent>,
    operations: Mutex<HashMap<String, Weak<tokio::sync::Mutex<()>>>>,
    /// Currently active proxies (local to this node).
    pub(crate) proxies: Mutex<HashMap<String, ProxyInfo>>,
}

impl ProxyState {
    pub(crate) fn new() -> Self {
        let (event_tx, _) = broadcast::channel(64);
        Self {
            event_tx,
            proxies: Mutex::new(HashMap::new()),
            operations: Mutex::new(HashMap::new()),
        }
    }

    // Hold across the provider reply and local state update. Operations on a
    // different listener never wait for this one to bind or drain.
    async fn lock_id(&self, id: &str) -> tokio::sync::OwnedMutexGuard<()> {
        let lock = {
            let mut locks = self.operations.lock().expect("proxy operations poisoned");
            locks.retain(|_, lock| lock.strong_count() != 0);
            match locks.get(id).and_then(Weak::upgrade) {
                Some(lock) => lock,
                None => {
                    let lock = Arc::new(tokio::sync::Mutex::new(()));
                    locks.insert(id.to_owned(), Arc::downgrade(&lock));
                    lock
                }
            }
        };
        lock.lock_owned().await
    }

    /// Record a runtime engine error: mark the proxy `Error` and emit
    /// [`ProxyEvent::Error`]. Errors for ids that never started are dropped
    /// — add-time failures are returned by [`Proxy::add`] itself, and
    /// re-emitting them here would announce a proxy that never existed.
    pub(crate) fn record_runtime_error(&self, id: String, code: String, message: String) {
        {
            let mut proxies = self.proxies.lock().expect("proxy state poisoned");
            match proxies.get_mut(&id) {
                Some(info) => info.status = ProxyStatus::Error(format!("[{code}] {message}")),
                None => return,
            }
        }
        let _ = self.event_tx.send(ProxyEvent::Error { id, code, message });
    }
}

/// Handle for interacting with the reverse proxy subsystem.
///
/// Obtained via [`Node::proxy()`]. Follows the same pattern as
/// [`FileTransfer`](crate::file_transfer::FileTransfer).
pub struct Proxy<'a, N: NetworkProvider + 'static> {
    node: &'a Node<N>,
}

impl<'a, N: NetworkProvider + 'static> Proxy<'a, N> {
    pub(crate) fn new(node: &'a Node<N>) -> Self {
        Self { node }
    }

    fn state(&self) -> &ProxyState {
        &self.node.proxy_state
    }

    /// Subscribe to proxy lifecycle events.
    pub fn subscribe(&self) -> broadcast::Receiver<ProxyEvent> {
        self.state().event_tx.subscribe()
    }

    /// Get a snapshot of all locally active proxies.
    pub fn list(&self) -> Vec<ProxyInfo> {
        self.state()
            .proxies
            .lock()
            .expect("proxy state poisoned")
            .values()
            .cloned()
            .collect()
    }

    /// Add a reverse proxy that forwards traffic from a port on the mesh to
    /// a local target — or, with `routes`, to several targets and static
    /// directories by path prefix (RFC 023 §7).
    ///
    /// Sends the `proxy:add` command to the sidecar and waits for confirmation.
    /// On success, stores the proxy in local state and emits a
    /// [`ProxyEvent::Started`] event.
    pub async fn add(&self, config: ProxyConfig) -> Result<ProxyInfo, NodeError> {
        // RFC 023 G4: proxy listeners honor the same reserved-port rule as
        // raw listeners instead of failing at the sidecar OS bind.
        crate::node::ensure_port_unreserved(config.listen_port, self.node.ws_port)?;
        validate_config(&config).map_err(NodeError::ConnectionFailed)?;

        let _operation = self.state().lock_id(&config.id).await;
        let params = proxy_add_params(&config);
        let result = self.node.network.proxy_add(params).await?;

        let info = ProxyInfo {
            funnel: config.funnel,
            id: result.id.clone(),
            name: config.name,
            listen_port: result.listen_port,
            target: config.target,
            url: result.url.clone(),
            status: ProxyStatus::Running,
        };

        // Store in local state
        self.state()
            .proxies
            .lock()
            .expect("proxy state poisoned")
            .insert(info.id.clone(), info.clone());

        // Emit event
        let _ = self.state().event_tx.send(ProxyEvent::Started {
            id: result.id,
            url: result.url,
            listen_port: result.listen_port,
        });

        Ok(info)
    }

    /// Replace the complete route table without restarting the listener.
    /// Unchanged routes retain their requests, WebSockets and resources.
    pub async fn update(&self, id: &str, update: ProxyUpdate) -> Result<ProxyInfo, NodeError> {
        validate_table(
            &update.routes,
            &update.allow,
            &update.accept_app_capabilities,
            &update.headers,
        )
        .map_err(NodeError::ConnectionFailed)?;
        let _operation = self.state().lock_id(id).await;
        {
            let proxies = self.state().proxies.lock().expect("proxy state poisoned");
            let info = proxies
                .get(id)
                .ok_or_else(|| NodeError::ConnectionFailed(format!("[NOT_FOUND] proxy {id}")))?;
            if info.funnel {
                validate_public(
                    info.listen_port,
                    true,
                    false,
                    &update.allow,
                    &update.accept_app_capabilities,
                    &update.routes,
                )
                .map_err(NodeError::ConnectionFailed)?;
            }
        }
        self.node.network.proxy_update(id, update).await?;
        let info = {
            let mut proxies = self.state().proxies.lock().expect("proxy state poisoned");
            let info = proxies
                .get_mut(id)
                .ok_or_else(|| NodeError::ConnectionFailed(format!("[NOT_FOUND] proxy {id}")))?;
            info.target = ProxyTarget::default();
            info.clone()
        };
        let _ = self
            .state()
            .event_tx
            .send(ProxyEvent::Updated { id: id.to_owned() });
        Ok(info)
    }

    /// Remove a reverse proxy by ID.
    ///
    /// Sends the `proxy:remove` command to the sidecar and waits for
    /// confirmation. On success, removes the proxy from local state and
    /// emits a [`ProxyEvent::Stopped`] event.
    pub async fn remove(&self, id: &str) -> Result<(), NodeError> {
        let _operation = self.state().lock_id(id).await;
        self.node.network.proxy_remove(id).await?;

        // Remove from local state
        self.state()
            .proxies
            .lock()
            .expect("proxy state poisoned")
            .remove(id);

        // Emit event
        let _ = self
            .state()
            .event_tx
            .send(ProxyEvent::Stopped { id: id.to_string() });

        Ok(())
    }
}

/// The provider's view of a validated config: every field `proxy:add`
/// carries, the serve's response headers and each route's own (RFC 030)
/// included, unchanged and in order.
fn proxy_add_params(config: &ProxyConfig) -> ProxyAddParams {
    ProxyAddParams {
        id: config.id.clone(),
        name: config.name.clone(),
        listen_port: config.listen_port,
        target_host: config.target.host.clone(),
        target_port: config.target.port,
        target_scheme: config.target.scheme.clone(),
        tls: config.tls,
        allow_non_loopback: config.allow_non_loopback,
        funnel: config.funnel,
        allow: config.allow.clone(),
        routes: config.routes.clone(),
        accept_app_capabilities: config.accept_app_capabilities.clone(),
        headers: config.headers.clone(),
    }
}

/// Config-shape validation shared by every binding (RFC 023 §7): route
/// prefixes are absolute, each route names exactly one backend, and option
/// combinations that would silently do nothing are rejected here rather
/// than half-applied by the engine.
fn is_loopback_backend(host: &str) -> bool {
    host == "localhost"
        || host
            .trim_start_matches('[')
            .trim_end_matches(']')
            .parse::<std::net::IpAddr>()
            .is_ok_and(|address| address.is_loopback())
}

fn validate_public(
    port: u16,
    tls: bool,
    allow_non_loopback: bool,
    allow: &[String],
    caps: &[String],
    routes: &[ProxyRoute],
) -> Result<(), String> {
    let problem = if !tls {
        Some("Funnel requires TLS")
    } else if !matches!(port, 443 | 8443 | 10000) {
        Some("Funnel requires port 443, 8443 or 10000")
    } else if allow_non_loopback {
        Some("Funnel accepts only loopback backends")
    } else if !allow.is_empty() || !caps.is_empty() || routes.iter().any(|r| !r.allow.is_empty()) {
        Some("public visitors have no tailnet login or capabilities")
    } else {
        None
    };
    if problem.is_none() {
        for target in routes.iter().filter_map(|route| route.target_url.as_ref()) {
            let uri = target
                .parse::<tokio_tungstenite::tungstenite::http::Uri>()
                .map_err(|_| "[INVALID_ROUTE] invalid public target URL".to_owned())?;
            if !uri.host().is_some_and(is_loopback_backend) {
                return Err("[TARGET_NOT_LOOPBACK] public backends must be loopback".into());
            }
        }
    }
    match problem {
        Some(detail) => Err(format!("[INVALID_FUNNEL] {detail}")),
        None => Ok(()),
    }
}
fn validate_config(config: &ProxyConfig) -> Result<(), String> {
    if config.funnel {
        if config.routes.is_empty()
            && config.target.port != 0
            && !is_loopback_backend(&config.target.host)
        {
            return Err("[TARGET_NOT_LOOPBACK] public backends must be loopback".into());
        }
        validate_public(
            config.listen_port,
            config.tls,
            config.allow_non_loopback,
            &config.allow,
            &config.accept_app_capabilities,
            &config.routes,
        )?;
    }

    validate_table(
        &config.routes,
        &config.allow,
        &config.accept_app_capabilities,
        &config.headers,
    )
}

fn validate_table(
    routes: &[ProxyRoute],
    allow: &[String],
    caps: &[String],
    headers: &[ProxyHeader],
) -> Result<(), String> {
    if routes.len() > 1024 {
        return Err("[TOO_MANY_ROUTES] a serve supports at most 1024 routes".into());
    }
    for route in routes {
        if !route.prefix.starts_with('/') {
            return Err(format!(
                "route prefix {:?} must start with '/'",
                route.prefix
            ));
        }
        match (&route.target_url, &route.dir) {
            (Some(_), Some(_)) => {
                return Err(format!(
                    "route {:?} sets both targetUrl and dir — pick one",
                    route.prefix
                ));
            }
            (None, None) => {
                return Err(format!(
                    "route {:?} needs a targetUrl or a dir",
                    route.prefix
                ));
            }
            _ => {}
        }
        if let Some(digest) = &route.static_index_sha256 {
            if route.dir.is_none()
                || digest.len() != 64
                || !digest
                    .bytes()
                    .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
            {
                return Err(format!(
                    "route {:?}: staticIndexSha256 requires a dir and a lowercase SHA-256",
                    route.prefix
                ));
            }
        }
        if route.fallback.is_some() && route.dir.is_none() {
            return Err(format!(
                "route {:?}: fallback only applies to dir routes",
                route.prefix
            ));
        }
        if route.strip_prefix && route.target_url.is_none() {
            return Err(format!(
                "route {:?}: stripPrefix only applies to targetUrl routes",
                route.prefix
            ));
        }
    }
    if allow.iter().any(|glob| glob.trim().is_empty()) {
        return Err("allow globs must be non-empty strings".into());
    }
    if routes
        .iter()
        .flat_map(|r| r.allow.iter())
        .any(|glob| glob.trim().is_empty())
    {
        return Err("route allow globs must be non-empty strings".into());
    }
    if let Some(bad) = caps.iter().find(|name| !is_app_capability_name(name)) {
        return Err(format!(
            "accept_app_capabilities entry {bad:?} is not a capability name ({{domain}}/{{path}})"
        ));
    }
    validate_response_headers(headers, routes)
}

/// Tailscale application-capability names are `{domain}/{path}` (KB 1537).
/// Mirrors the sidecar's `validateAcceptAppCaps`: a name without a slash or
/// with whitespace/control characters cannot match a grant, so it is a typo
/// that would forward nothing.
fn is_app_capability_name(name: &str) -> bool {
    !name.is_empty()
        && name.len() <= 256
        && name.contains('/')
        && !name.chars().any(|c| c.is_whitespace() || c.is_control())
}

/// Most response headers one effective list may carry (RFC 030): a serve's
/// own list, or a route's list merged over it.
pub const MAX_RESPONSE_HEADERS: usize = 32;

/// Longest response header name, in bytes (RFC 030).
pub const MAX_RESPONSE_HEADER_NAME_BYTES: usize = 64;

/// Longest response header value, in bytes (RFC 030).
pub const MAX_RESPONSE_HEADER_VALUE_BYTES: usize = 8192;

/// Most bytes, each name plus its value, one effective list may carry
/// (RFC 030).
pub const MAX_RESPONSE_HEADERS_BYTES: usize = 16 * 1024;

/// Response header names a serve may never set, lowercase, besides any
/// `proxy-*` name ([`REFUSED_RESPONSE_HEADER_PREFIX`]). The hop-by-hop names
/// (RFC 7230 §6.1) describe one connection, not the response; the engine owns
/// `Content-Length` (it frames each body) and `Host`; `Set-Cookie` would give
/// every caller of the serve the same session; and the names that describe
/// one body (`Content-Type`, `Content-Encoding`, `Content-Range`, `ETag`,
/// `Last-Modified`) would give every file of the serve the same MIME type,
/// encoding, range or validator. The sidecar holds the same list
/// (`refusedResponseHeaders`), and `response_headers_vectors.json` pins both.
const REFUSED_RESPONSE_HEADERS: [&str; 14] = [
    "connection",
    "keep-alive",
    "te",
    "trailer",
    "transfer-encoding",
    "upgrade",
    "set-cookie",
    "content-length",
    "host",
    "content-type",
    "content-encoding",
    "content-range",
    "etag",
    "last-modified",
];

/// Every `Proxy-*` name is hop-by-hop or belongs to a proxy's own exchange
/// (`Proxy-Authenticate`, `Proxy-Connection`), so a serve sets none of them.
const REFUSED_RESPONSE_HEADER_PREFIX: &str = "proxy-";

/// Response headers (RFC 030): each list on its own, then every list a
/// response can carry — the serve's own (a v1 serve, and the engine's 404 for
/// an unmatched path) and each route's merged over it. The sidecar's
/// `validateResponseHeaders` checks the same rules in the same order; both are
/// tested against `response_headers_vectors.json`.
fn validate_response_headers(headers: &[ProxyHeader], routes: &[ProxyRoute]) -> Result<(), String> {
    validate_header_list("serve headers", headers)?;
    validate_effective_headers("serve headers", headers, &[])?;
    for route in routes {
        if route.headers.is_empty() {
            continue;
        }
        let scope = format!("route {:?} headers", route.prefix);
        validate_header_list(&scope, &route.headers)?;
        validate_effective_headers(&scope, headers, &route.headers)?;
    }
    Ok(())
}

/// One list (a serve's or a route's) on its own: the count, each header, and
/// no name twice (ASCII case-insensitive).
fn validate_header_list(scope: &str, headers: &[ProxyHeader]) -> Result<(), String> {
    if headers.len() > MAX_RESPONSE_HEADERS {
        return Err(format!(
            "{scope}: more than {MAX_RESPONSE_HEADERS} response headers"
        ));
    }
    let mut seen = HashSet::with_capacity(headers.len());
    for header in headers {
        validate_header(scope, header)?;
        if !seen.insert(header.name.to_ascii_lowercase()) {
            return Err(format!(
                "{scope}: header {:?} appears twice (names are case-insensitive)",
                header.name
            ));
        }
    }
    Ok(())
}

/// One header: the name's length, its token grammar and the refused names,
/// then the value's emptiness, length, bytes and edges. An error names the
/// header but never echoes a value, nor a name past the length bound.
fn validate_header(scope: &str, header: &ProxyHeader) -> Result<(), String> {
    let name = header.name.as_str();
    if name.len() > MAX_RESPONSE_HEADER_NAME_BYTES {
        return Err(format!(
            "{scope}: a header name is longer than {MAX_RESPONSE_HEADER_NAME_BYTES} bytes"
        ));
    }
    if name.is_empty() || !name.bytes().all(is_header_token_byte) {
        return Err(format!(
            "{scope}: header name {name:?} is not an RFC 7230 token"
        ));
    }
    let lower = name.to_ascii_lowercase();
    if lower.starts_with(REFUSED_RESPONSE_HEADER_PREFIX)
        || REFUSED_RESPONSE_HEADERS.contains(&lower.as_str())
    {
        return Err(format!(
            "{scope}: header {name:?} is hop-by-hop or set by the engine and cannot be configured"
        ));
    }
    let value = header.value.as_bytes();
    if value.is_empty() {
        return Err(format!("{scope}: header {name:?} has an empty value"));
    }
    if value.len() > MAX_RESPONSE_HEADER_VALUE_BYTES {
        return Err(format!(
            "{scope}: header {name:?} value is longer than {MAX_RESPONSE_HEADER_VALUE_BYTES} bytes"
        ));
    }
    if !value.iter().copied().all(is_header_value_byte) {
        return Err(format!(
            "{scope}: header {name:?} value has a byte other than VCHAR, SP or HTAB"
        ));
    }
    let whitespace = |b: Option<&u8>| matches!(b, Some(b' ' | b'\t'));
    if whitespace(value.first()) || whitespace(value.last()) {
        return Err(format!(
            "{scope}: header {name:?} value has leading or trailing whitespace"
        ));
    }
    Ok(())
}

/// The list a response actually carries, checked against the bounds: `route`
/// merged over `serve`, a route header replacing the serve header of the same
/// name (ASCII case-insensitive). With `route` empty it is the serve's own.
fn validate_effective_headers(
    scope: &str,
    serve: &[ProxyHeader],
    route: &[ProxyHeader],
) -> Result<(), String> {
    let mut effective: HashMap<String, usize> = HashMap::new();
    for header in serve.iter().chain(route) {
        effective.insert(
            header.name.to_ascii_lowercase(),
            header.name.len() + header.value.len(),
        );
    }
    if effective.len() > MAX_RESPONSE_HEADERS {
        return Err(format!(
            "{scope}: more than {MAX_RESPONSE_HEADERS} response headers"
        ));
    }
    if effective.values().sum::<usize>() > MAX_RESPONSE_HEADERS_BYTES {
        return Err(format!(
            "{scope}: response headers exceed {MAX_RESPONSE_HEADERS_BYTES} bytes"
        ));
    }
    Ok(())
}

/// An RFC 7230 `tchar`: the bytes a header name (a `token`) is made of.
fn is_header_token_byte(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b"!#$%&'*+-.^_`|~".contains(&b)
}

/// A byte a header value may hold: visible ASCII (`VCHAR`), space or
/// horizontal tab. No control byte, no DEL, no `obs-text`.
fn is_header_value_byte(b: u8) -> bool {
    b == b'\t' || (b' '..=b'~').contains(&b)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn base_config(routes: Vec<ProxyRoute>) -> ProxyConfig {
        ProxyConfig {
            id: "p".into(),
            name: "p".into(),
            listen_port: 8443,
            target: ProxyTarget::default(),
            announce: true,
            tls: true,
            allow_non_loopback: false,
            funnel: false,
            allow: vec![],
            routes,
            accept_app_capabilities: vec![],
            headers: vec![],
        }
    }

    #[test]
    fn public_serve_vectors_match_the_sidecar() {
        #[derive(serde::Deserialize)]
        #[serde(rename_all = "camelCase")]
        struct Case {
            name: String,
            valid: bool,
            funnel: bool,
            listen_port: u16,
            tls: Option<bool>,
            #[serde(default)]
            allow_non_loopback: bool,
            #[serde(default)]
            allow: Vec<String>,
            #[serde(default)]
            accept_app_caps: Vec<String>,
            #[serde(default)]
            routes: Vec<ProxyRoute>,
        }
        for c in serde_json::from_str::<Vec<Case>>(include_str!("funnel_vectors.json")).unwrap() {
            let mut config = base_config(c.routes);
            config.funnel = c.funnel;
            config.listen_port = c.listen_port;
            config.tls = c.tls.unwrap_or(true);
            config.allow_non_loopback = c.allow_non_loopback;
            config.allow = c.allow;
            config.accept_app_capabilities = c.accept_app_caps;
            assert_eq!(validate_config(&config).is_ok(), c.valid, "{}", c.name);
        }
    }

    #[test]
    fn validate_accept_app_capabilities() {
        let mut config = base_config(vec![]);
        config.accept_app_capabilities = vec!["vibecook.dev/cap/flux".into()];
        assert!(validate_config(&config).is_ok());
        for bad in ["", "noslash", "has space/x", "tab\t/x"] {
            config.accept_app_capabilities = vec![bad.into()];
            assert!(validate_config(&config).is_err(), "{bad:?} accepted");
        }
    }

    fn url_route(prefix: &str) -> ProxyRoute {
        ProxyRoute {
            prefix: prefix.into(),
            target_url: Some("http://localhost:3000".into()),
            dir: None,
            fallback: None,
            static_index_sha256: None,
            vault_lease: None,
            strip_prefix: false,
            allow: vec![],
            headers: vec![],
        }
    }

    #[test]
    fn validate_accepts_v1_shape_and_mixed_routes() {
        assert!(validate_config(&base_config(vec![])).is_ok());
        let dir_route = ProxyRoute {
            prefix: "/".into(),
            target_url: None,
            dir: Some("/srv/public".into()),
            fallback: Some("/index.html".into()),
            static_index_sha256: None,
            vault_lease: None,
            strip_prefix: false,
            allow: vec![],
            headers: vec![],
        };
        assert!(validate_config(&base_config(vec![url_route("/api"), dir_route])).is_ok());
    }

    #[test]
    fn validate_rejects_bad_routes() {
        // Relative prefix.
        assert!(validate_config(&base_config(vec![url_route("api")])).is_err());
        // Both backends.
        let mut both = url_route("/x");
        both.dir = Some("/srv".into());
        assert!(validate_config(&base_config(vec![both])).is_err());
        // Neither backend.
        let mut neither = url_route("/x");
        neither.target_url = None;
        assert!(validate_config(&base_config(vec![neither])).is_err());
        // fallback without dir.
        let mut fb = url_route("/x");
        fb.fallback = Some("/index.html".into());
        assert!(validate_config(&base_config(vec![fb])).is_err());
        // stripPrefix on a dir route.
        let strip_dir = ProxyRoute {
            prefix: "/x".into(),
            target_url: None,
            dir: Some("/srv".into()),
            fallback: None,
            static_index_sha256: None,
            vault_lease: None,
            strip_prefix: true,
            allow: vec![],
            headers: vec![],
        };
        assert!(validate_config(&base_config(vec![strip_dir])).is_err());
    }

    #[test]
    fn validate_rejects_empty_allow_globs() {
        let mut config = base_config(vec![]);
        config.allow = vec!["*@corp.com".into(), "  ".into()];
        assert!(validate_config(&config).is_err());

        let mut route = url_route("/api");
        route.allow = vec![String::new()];
        assert!(validate_config(&base_config(vec![route])).is_err());
    }

    // ── Response headers (RFC 030) ─────────────────────────────────────

    /// The shared table. The sidecar's Go tests read the same file, so the
    /// two validators cannot drift apart; VibeField copies it.
    const RESPONSE_HEADER_VECTORS: &str = include_str!("response_headers_vectors.json");

    #[derive(serde::Deserialize)]
    struct Vectors {
        bounds: VectorBounds,
        refused: Vec<String>,
        cases: Vec<VectorCase>,
    }

    #[derive(serde::Deserialize)]
    #[serde(rename_all = "camelCase")]
    struct VectorBounds {
        max_headers: usize,
        max_name_bytes: usize,
        max_value_bytes: usize,
        max_list_bytes: usize,
    }

    #[derive(serde::Deserialize)]
    #[serde(rename_all = "camelCase")]
    struct VectorCase {
        id: String,
        #[serde(default)]
        serve: Vec<VectorHeader>,
        route: Option<Vec<VectorHeader>>,
        serve_fill: Option<VectorFill>,
        route_fill: Option<VectorFill>,
        ok: bool,
        error: Option<String>,
    }

    #[derive(serde::Deserialize)]
    struct VectorHeader {
        name: String,
        value: String,
        repeat: Option<usize>,
    }

    #[derive(serde::Deserialize)]
    struct VectorFill {
        prefix: String,
        count: usize,
    }

    fn vectors() -> Vectors {
        serde_json::from_str(RESPONSE_HEADER_VECTORS).expect("the vector file parses")
    }

    /// A vector list as headers: each value its unit repeated `repeat` times,
    /// then `fill`'s generated `{prefix}1..{prefix}N`, each valued `v`.
    fn vector_headers(list: &[VectorHeader], fill: Option<&VectorFill>) -> Vec<ProxyHeader> {
        let mut headers: Vec<ProxyHeader> = list
            .iter()
            .map(|h| header(&h.name, &h.value.repeat(h.repeat.unwrap_or(1))))
            .collect();
        if let Some(fill) = fill {
            for i in 1..=fill.count {
                headers.push(header(&format!("{}{i}", fill.prefix), "v"));
            }
        }
        headers
    }

    /// A case's config: its serve list on the serve, and its route list (when
    /// it has one) on a single `/` dir route.
    fn vector_config(case: &VectorCase) -> ProxyConfig {
        let mut config = base_config(vec![]);
        config.headers = vector_headers(&case.serve, case.serve_fill.as_ref());
        if case.route.is_some() || case.route_fill.is_some() {
            let mut route = dir_route("/");
            let list = case.route.as_deref().unwrap_or(&[]);
            route.headers = vector_headers(list, case.route_fill.as_ref());
            config.routes = vec![route];
        }
        config
    }

    fn header(name: &str, value: &str) -> ProxyHeader {
        ProxyHeader {
            name: name.into(),
            value: value.into(),
        }
    }

    #[test]
    fn indexed_files_require_dir_and_digest() {
        let mut route = dir_route("/");
        let digest = "ab".repeat(32);
        route.static_index_sha256 = Some(digest.clone());
        assert!(validate_config(&base_config(vec![route.clone()])).is_ok());
        let wire = serde_json::to_value(&route).unwrap();
        assert_eq!(wire["staticIndexSha256"], digest);
        assert_eq!(serde_json::from_value::<ProxyRoute>(wire).unwrap(), route);
        for bad in [
            "".to_owned(),
            "a".repeat(63),
            "AB".repeat(32),
            "g".repeat(64),
        ] {
            route.static_index_sha256 = Some(bad);
            assert!(validate_config(&base_config(vec![route.clone()])).is_err());
        }
        let mut url = url_route("/");
        url.static_index_sha256 = Some(digest);
        assert!(validate_config(&base_config(vec![url])).is_err());
    }

    fn dir_route(prefix: &str) -> ProxyRoute {
        ProxyRoute {
            prefix: prefix.into(),
            target_url: None,
            dir: Some("/srv".into()),
            fallback: None,
            static_index_sha256: None,
            vault_lease: None,
            strip_prefix: false,
            allow: vec![],
            headers: vec![],
        }
    }

    #[test]
    fn response_header_vectors_hold() {
        let vectors = vectors();
        assert!(vectors.cases.len() > 50, "the table lost its cases");
        for case in &vectors.cases {
            match (case.ok, validate_config(&vector_config(case))) {
                (true, Ok(())) => {}
                (true, Err(e)) => panic!("{}: refused: {e}", case.id),
                (false, Ok(())) => panic!("{}: accepted", case.id),
                (false, Err(e)) => {
                    let want = case.error.as_deref().unwrap_or("<no error named>");
                    assert!(e.contains(want), "{}: {e:?} lacks {want:?}", case.id);
                }
            }
        }
    }

    #[test]
    fn response_header_bounds_and_refused_names_are_the_vectors() {
        let vectors = vectors();
        let bounds = &vectors.bounds;
        assert_eq!(bounds.max_headers, MAX_RESPONSE_HEADERS);
        assert_eq!(bounds.max_name_bytes, MAX_RESPONSE_HEADER_NAME_BYTES);
        assert_eq!(bounds.max_value_bytes, MAX_RESPONSE_HEADER_VALUE_BYTES);
        assert_eq!(bounds.max_list_bytes, MAX_RESPONSE_HEADERS_BYTES);
        let mut ours = Vec::from(REFUSED_RESPONSE_HEADERS.map(String::from));
        ours.push(format!("{REFUSED_RESPONSE_HEADER_PREFIX}*"));
        let mut theirs = vectors.refused;
        ours.sort();
        theirs.sort();
        assert_eq!(ours, theirs);
    }

    #[test]
    fn response_header_errors_name_their_list() {
        let mut config = base_config(vec![]);
        config.headers = vec![header("Set-Cookie", "s=1")];
        let err = validate_config(&config).unwrap_err();
        assert!(err.starts_with("serve headers: "), "{err}");

        let mut route = url_route("/api");
        route.headers = vec![header("Connection", "close")];
        let err = validate_config(&base_config(vec![route])).unwrap_err();
        assert!(err.starts_with("route \"/api\" headers: "), "{err}");
    }

    #[test]
    fn response_header_errors_never_echo_a_value() {
        let mut config = base_config(vec![]);
        let long = "secret".repeat(2000);
        for value in ["secret\nvalue", " secret", long.as_str()] {
            config.headers = vec![header("X-Token", value)];
            let err = validate_config(&config).unwrap_err();
            assert!(!err.contains("secret"), "{err}");
        }
    }

    #[test]
    fn a_route_without_headers_inherits_the_serves_checks() {
        // The serve's own list is checked once, as the list an unmatched
        // request and a header-less route carry.
        let mut config = base_config(vec![url_route("/api"), dir_route("/")]);
        config.headers = vec![header("Content-Security-Policy", "default-src 'self'")];
        assert!(validate_config(&config).is_ok());
        config.headers.push(header("Host", "evil.example"));
        assert!(validate_config(&config).is_err());
    }

    #[test]
    fn proxy_add_params_carry_the_serve_and_route_headers() {
        // `Proxy::add` hands the provider exactly this. A list lost here
        // would pass every validation test and serve without the policy.
        let mut api = url_route("/api");
        api.headers = vec![header("X-Frame-Options", "DENY")];
        let mut config = base_config(vec![api, dir_route("/")]);
        config.headers = vec![
            header("Content-Security-Policy", "default-src 'self'"),
            header("Referrer-Policy", "no-referrer"),
        ];
        let params = proxy_add_params(&config);
        assert_eq!(params.headers, config.headers);
        assert_eq!(params.routes, config.routes);
        assert_eq!(
            params.routes[0].headers,
            vec![header("X-Frame-Options", "DENY")]
        );
        assert!(params.routes[1].headers.is_empty());
        assert_eq!(params.listen_port, config.listen_port);
        assert_eq!(params.target_host, config.target.host);
    }

    #[test]
    fn runtime_errors_only_mark_known_proxies() {
        let state = ProxyState::new();
        let mut rx = state.event_tx.subscribe();

        // Unknown id: dropped (add-time failures are returned by add()).
        state.record_runtime_error("ghost".into(), "SERVE_ERROR".into(), "boom".into());
        assert!(rx.try_recv().is_err());

        state.proxies.lock().unwrap().insert(
            "web".into(),
            ProxyInfo {
                funnel: false,
                id: "web".into(),
                name: "web".into(),
                listen_port: 8443,
                target: ProxyTarget::default(),
                url: "https://x.ts.net:8443".into(),
                status: ProxyStatus::Running,
            },
        );
        state.record_runtime_error("web".into(), "CONNECTION_REFUSED".into(), "down".into());
        match rx.try_recv() {
            Ok(ProxyEvent::Error { id, code, .. }) => {
                assert_eq!(id, "web");
                assert_eq!(code, "CONNECTION_REFUSED");
            }
            other => panic!("expected Error event, got {other:?}"),
        }
        let proxies = state.proxies.lock().unwrap();
        assert!(matches!(
            proxies.get("web").unwrap().status,
            ProxyStatus::Error(_)
        ));
    }
}
