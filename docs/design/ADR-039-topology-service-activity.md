# ADR-039 — Recent services in topology

## Context

The topology inventory retains services across telemetry gaps so that references,
operator-defined relationships and historical investigations keep working.
A short-lived test environment can leave many valid service identities behind.
Their disconnected nodes used to determine the zoom level of the entire graph.
An active service can also lack a device identifier, so connectivity alone
cannot distinguish a quiet deployment from an unbound one.

## Decision

Reuse the APM deployment query and its five-minute observation window. Native
resource samples can include idle applications. Trace-only services require a
new or changing span counter. Activity describes observed telemetry. It does
not guarantee process health or availability.

The existing single Manager reconciler runs every 30 seconds. On a complete
snapshot it records the latest sample time per environment, service namespace
and service name, including samples with no known host. The node ID stays
stable. Reconciliation updates activity and the managed deployment links in
one transaction. A complete empty vector marks the discovered services
inactive. Query errors, warnings, partial or null results, invalid rows,
over-budget snapshots and transaction failures leave the last result intact.
The UI reports a pending first sync after restart and warns after 90 seconds
without a successful refresh.

Manager migration adds nullable `service_active` and `last_seen_at` to `nodes`.
Manual nodes and unclassified rows remain visible. No historical time is
inferred from creation or edit timestamps. Rollback can leave the columns
in place. A downgraded Manager ignores them.

## Views and compatibility

* Node and relation lists accept `service_scope=recent` or `all`. Omission
  preserves the full inventory. Filtering applies before pagination and
  counting, including both endpoints of a relation. The node response provides
  `service_snapshot` and the count of matching `hidden_services` when nonzero.
  Direct node and neighbor lookups retain historical access.
* The graph, node list and relation candidate search start with recent services.
  The two tabs share their scope. The candidate search can include history.
  `find_topology_node` accepts the same optional scope and returns service context.
* After applying view filters, keep unconnected nodes in a separate area.
  The optional orphan filter removes them from both the view and its count.
  Only equivalent APM leaves with the same environment, namespace and sole
  deployment target share a tile. Every member opens its original node.
  Counts describe actual nodes and relations. Visual grouping never rewrites
  identities, adds links or changes traversal.
* The graph still requests up to 2,000 nodes and 5,000 links. It warns if
  truncated. The page polls while visible and retains the last successful
  response for the current query during a refresh failure.
