//! Public HTTP serving through the node's Tailscale Funnel (RFC 033).
pub use crate::network::{FunnelState, FunnelStatus};
use crate::{network::NetworkProvider, NodeError};
use tokio::sync::broadcast;

/// The local node's public-serving capability. Obtain it with `Node::funnel()`.
///
/// A node reads no Funnel status, and never asks the tailnet's control server
/// about Funnel, until something asks: a subscription,
/// [`status`](Self::status) or a public serve.
pub struct Funnel<'a, N: NetworkProvider> {
    pub(crate) network: &'a N,
}
impl<N: NetworkProvider> Funnel<'_, N> {
    /// Read the node's current grant and any approval instructions from control.
    /// When control cannot be asked, the state still names what the node lacks
    /// and the approval link is absent.
    pub async fn status(&self) -> Result<FunnelStatus, NodeError> {
        Ok(self.network.funnel_status().await?)
    }
    /// Changes to the node's Funnel access. The subscription alone is enough,
    /// taken at any time, before the node starts included: once the node runs
    /// (sidecar protocol 15), a subscriber present when the watch begins
    /// receives the status at that moment, then one event per change. A later
    /// subscriber receives changes only, so read [`status`](Self::status) for
    /// the current one; subscribing first covers a change during the read.
    ///
    /// With a sidecar older than protocol 15 the channel stays open and
    /// silent, since a subscription can be taken before the sidecar says which
    /// protocol it speaks; [`status`](Self::status) reports it as unsupported.
    /// A provider without Funnel support returns a closed channel.
    pub fn subscribe(&self) -> broadcast::Receiver<FunnelStatus> {
        self.network.funnel_changes()
    }
}
