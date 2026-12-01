# Draft: CR-preserving Data Connect Hub capability removal

This is the Feast-side follow-up to
[Feast module operator #61](https://github.com/opendatahub-io/feast-module-operator/pull/61),
paired with [DCH #563](https://github.com/opendatahub-io/data-connect-hub/pull/563).
**This document does not implement the new behavior. The current controller
still requires deletion of user-owned DCS applications before teardown.**

Neither this follow-up nor the independent readiness/singleton/placement fixes
in [DCH #562](https://github.com/opendatahub-io/data-connect-hub/pull/562) are merge
prerequisites for #61. The new removal protocol must not be enabled until both
implementations and a matching DCH controller image are available and tested.

## Current behavior and precedent

In #61, `prepareDataConnectHub` calls `deleteDCHService` before rendering/GC when
DCH is disabled. `cleanupClusterResources` also runs DCH cleanup during module
deletion. The current `deleteDCHService` deletes legacy module-owned application
CRs and waits for their finalizers, but returns an error for user-owned CRs,
requiring the administrator to delete them first. Controller/RBAC removal is
therefore blocked by the existence of a user application rather than its
cleanup state.

Existing Feature Store/Data Registry capability configuration uses
`feast-capabilities-config` and explicit enabled/disabled flags. Feast cleans up
application operands while preserving user CRs. Full module removal uses a
ConfigMap finalizer handshake: the module writes teardown intent, retains the
Feast controller, waits for `feast.dev/capabilities-config-cleanup`, and proceeds
after release. Its existing five-minute timeout emits a warning and permits
removal with manual recovery outstanding; that is not successful cleanup.

The detailed precedent, source revisions, and DCH cleanup/preservation duties
are recorded in
[the DCH companion](https://github.com/opendatahub-io/data-connect-hub/pull/563).

## Proposed sequence

1. The platform projects DCH Removed from DSC to the Data module. No new
   Platform module or separate DCH module CR is introduced.
2. Feast records explicit disablement in every applicable **module-owned**
   `opendatahub-dataconnecthub-config` ConfigMap, preserving its existing
   platform/Gateway defaults and any DCH cleanup finalizer. Keep configuration,
   dc-controller, its ServiceAccount, and its RBAC alive while cleanup runs.
3. DCH observes disablement before provisioning. It pauses secondary
   reconcilers that could recreate resources, explicitly deletes application
   operands and supporting resources, and retries incomplete cleanup.
4. DCH preserves user DCS UIDs/specs, reports `Ready=False` with a disabled
   reason, and releases its application cleanup finalizer and singleton claim
   after cleanup. It acknowledges completion on the coordination object only
   after all relevant application cleanup obligations are finished.
5. Feast waits for that acknowledgment, **not for user DCS disappearance**.
   Then normal GC/module cleanup removes dc-controller and its supporting
   resources and releases/deletes the module-owned configuration when safe.
6. Re-enable recreates platform configuration/controller resources; DCH resumes
   reconciliation of preserved applications against the administrator's
   database and credential Secrets.

The normal capability-disabled path and the `FeastOperator` deletion finalizer
must share this ordering. DCH-only removal must not disturb Feature Store or
Data Registry. Full DSC/module removal must not bypass the handshake.

## Proposed protocol (requires matching DCH implementation)

- Coordination object: the existing module-owned DCH ConfigMap in the
  DSC-selected infrastructure namespace. Discover old module-owned configuration
  namespaces too; do not silently abandon cleanup after a namespace change.
- Proposed signal: `data["capability.managementState"]`, with `Managed` or
  `Removed`. Absence/manual deletion is not teardown intent. Invalid values
  must fail safely rather than start destructive cleanup.
- DCH registers a cleanup finalizer plus an explicit version/registration
  acknowledgment while Managed. The exact registration/finalizer fields must
  be agreed with DCH before code is enabled. A missing finalizer from an old or
  inert controller is **not** evidence of completed cleanup.
- On Removed, Feast writes the intent and records its start time idempotently,
  retains resources while cleanup is pending, and observes a current-protocol
  acknowledgment before removing the controller.
- No-application installations must acknowledge cleanup without requiring an
  existing DCS reconcile event. Unsupported/older-image behavior must be
  explicit; missing registration must never silently bypass cleanup.
- Preserve DCH's finalizer during normal configuration reconciliation and
  distinguish manual ConfigMap deletion from intentional uninstall.
- A five-minute timeout matching the Feast/DR precedent is a **proposal**, not
  an approved or implemented policy. Agree on the warning/status, recovery path,
  and whether an unavailable or unsupported controller permits forced progress.

## Ownership and preservation

The module must never adopt, mutate the spec of, or delete a user-owned DCS.
Its continued existence is not a teardown error. Legacy module-owned DCS
handling must remain explicit and must not skip required application cleanup.

Capability removal preserves:

- PostgreSQL and connection/type records in it;
- administrator database configuration, credentials, and certificates;
- tenant connection credential Secrets and user connection-type ConfigMaps;
- infrastructure namespaces and DCH CRDs;
- user DCS UIDs/specs, with status indicating disablement.

"Application workloads" means the REST/Flight Deployments and their pods,
together with application-managed Services, generated ConfigMaps,
ServiceAccounts, network policies, routing/grants, monitoring, initialization
seeds, and access grants. DCH owns that cleanup. Feast owns removal of
dc-controller and module-managed controller resources after acknowledgment.
Keeping the DCS means owner-reference garbage collection alone is insufficient.

## Implementation map and acceptance checks

- [ ] `prepareDataConnectHub`: write Managed while enabled; on Removed call a
      shared signal/wait/remove helper before rendering or GC can remove DCH.
- [ ] `cleanupClusterResources`: use the same handshake even when the module
      spec still has DCH Managed but the module itself is being deleted.
- [ ] Replace the user-owned-application error in `deleteDCHService`; wait for
      cleanup acknowledgment rather than deleting user CRs or their finalizers.
- [ ] Keep `deleteDCHConfig` after acknowledgment. Protect the coordination
      object's lifetime and DCH finalizer against normal SSA/GC reconciliation.
- [ ] Set a useful pending-removal condition/requeue. Do not publish Removed
      while cleanup is pending, timed out, or unsupported without stating it.
- [ ] Resolve old/unknown controller compatibility and timeout policy explicitly.
- [ ] Refresh DCH manifest/image pins only once a matching accepted image
      implements the protocol. Do not use an unreviewed image override as proof
      that default release artifacts support the handshake.
- [ ] Unit tests: explicit intent before removal, repeated reconciles, missing
      or invalid configuration, no application, user/legacy applications,
      cleanup failure, stale/missing registration, ownership conflicts,
      namespace changes, interruption, timeout policy, and re-enable.
- [ ] Update `test/integration/dataconnecthub_lifecycle_test.go`: retain a
      user-owned DCS with the same UID/spec while a simulated handshake holds
      the controller/RBAC, then release acknowledgment and verify actual GC.
      Keep legacy-application coverage separately. A simulated handshake is not
      validation of dc-controller's real cleanup.
- [ ] Integration tests assert database Secret and tenant Secret UIDs/content,
      infrastructure namespace, CRDs, and unaffected Feast/DR resources survive.
- [ ] Coordinated live DCH/Feast tests: capability disable/re-enable, full
      module/DSC deletion, partial cleanup failure, and controller restart.

No new DCH controller or database RBAC is justified by this document. Generate
and verify actual RBAC/chart changes only if implementation introduces a real
permission requirement.
