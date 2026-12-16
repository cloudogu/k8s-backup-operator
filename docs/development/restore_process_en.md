# Restore Process

A CES restore restores a CES backup into the namespace. The restore controller determines which backup units of the
backup to restore and creates an associated Velero restore for each one. `ProviderSucceeded` summarizes the
results across those units. With `spec.excludedDogus`, `spec.excludedComponents` and options, the restore can be applied
only in parts. A legacy backup without units is restored as a whole by a single Velero restore with the same name of the
CES restore.

The controller works in stages: each reconciliation runs the stages in order until one of them writes the restore, has
to wait, or fails. Conditions record progress, but the cluster resources stay the source of truth, so a restarted
operator resumes where the previous run stopped. Unlike the backup controller, the restore controller also watches its
own Velero restores. Their phase changes trigger the next reconciliation directly. After the Velero resources have been
created, timed requeues are usually only a safety net.

## Restore Workflow

The whole restore is limited by `RESTORE_TIMEOUT_MINUTES` (default: 60 minutes). It is measured from
`status.startTimestamp`, which the controller sets once the restore holds the lease. Waiting for another backup or
restore therefore does not count.

1. The controller initializes the conditions `Succeeded`, `Prepared`, `ProviderSucceeded` and `WorkloadsRecovered`
   as `Unknown`, adds its finalizer and labels, and acquires the [shared lease for backup and restore](parallel_access_en.md).
2. Before anything destructive happens, it waits until Velero is ready (`Prepared=False`) and checks that the backup
   can be restored as requested.
   This includes checking that the backup exists, the exclusions match it, and the backup units being restored are usable.
   It also checks that no Velero restore with one of the expected names belongs to someone else. A failed check ends the
   restore with `Succeeded=False`.
3. It activates maintenance mode (best effort), protects the `ServiceAccountRequests` of the restored dogus and
   components (`k8s.cloudogu.com/deletion-policy: keep-service-account`), deletes the resources that are about to be
   restored and then scales down the workloads (`Prepared=True`). Scaling down follows the deletion, so that the dogu
   operator does not scale the workloads up again.
4. It creates the Velero restores of the units one after another: the next unit starts once the previous one finished.
   Each Velero restore adds the annotation `wasRestored: yes` to the dogus via a resource modifier. The result is
   reported in `ProviderSucceeded`.
5. It scales the workloads back up, waits until they are ready, removes the temporary replica labels and deactivates
   maintenance mode. Only then does it set `WorkloadsRecovered=True` and `Succeeded=True`, which releases the lease.

Preparation runs only once: if `Prepared=True` is set or a Velero restore owned by this restore exists, the
preparation steps and checks are skipped.

## Unit Status

While observing the Velero restores, the controller writes the status of every restored unit (`status.globalConfig`,
`status.v2Dogus`, `status.dogus`, `status.components`) together with `ProviderSucceeded`. Its structure matches the
backup status. Excluded or ignored units are omitted. The metadata comes from the labels and annotations of the Velero
backups: the versions of the V2 and V3 dogus and of the components, the FQDN and domain (only with the `global-config`
unit), and the `status.blueprintId` and `status.backupCoverage` of the backup. `status.restoreCoverage` is `partial` as
soon as the spec excludes or ignores parts of the backup, and `full` otherwise.

| Velero restore of the unit                      | `state`     | `reason`                      |
|-------------------------------------------------|-------------|-------------------------------|
| not created yet                                 | empty       | `ProviderRestorePending`      |
| `New`                                           | empty       | `ProviderRestorePending`      |
| `Running`                                       | empty       | `ProviderRestoreRunning`      |
| unknown phase                                   | empty       | `ProviderRestoreStateUnknown` |
| `Completed`                                     | `Succeeded` | `ProviderRestoreCompleted`    |
| `PartiallyFailed`, `Failed`, `FailedValidation` | `Failed`    | `ProviderRestoreFailed`       |
| aborted at the timeout or never started         | `Failed`    | `ProviderRestoreTimedOut`     |

On a failure, `message` contains the phase, the number of errors and warnings, and the `failureReason` and validation
errors of the Velero restore. `providerRef` references the Velero restore as soon as it exists. An older backup without
units has no unit status; its `status.restoreCoverage` is always `full`.

## Failure and Deletion

If Velero fails the restore of a unit, the remaining units still run (best effort). Once all of them finished, the
controller sets `ProviderSucceeded=False` and runs the workload recovery: it scales the workloads back up and deactivates maintenance mode, so that one can log in to the system and
analyze the failure. Only then does it set `Succeeded=False`.

If the timeout expires while the controller still waits for Velero to become ready, the restore ends with
`Succeeded=False` and the reason `RestoreTimedOut` without touching the system. If the Velero restores are not decided
when it expires, e.g. because Velero is no longer running, the controller starts no further units, deletes the
unfinished Velero restores and sets `ProviderSucceeded=False` with the reason `ProviderRestoreTimedOut`. The deletion
prevents Velero from restoring a waiting restore into the running system later on. The controller does not wait until
they are actually gone, because a Velero that is not running would never remove its finalizer.
The same workload recovery as for a failed Velero restore follows.

If the workloads are not ready when the timeout expires, the controller sets `WorkloadsRecovered=False` with the reason
`WorkloadsReadinessTimedOut`. It still removes the temporary replica labels, deactivates maintenance mode and ends the
restore with `Succeeded=False`. If a Velero restore failed as well, it stays the reason of `Succeeded`.

Since `Succeeded=False` is terminal, the lease is released and another backup or restore can start. Errors in other
steps are retried with backoff.

A deletion request takes precedence over the workflow. The controller deletes its own Velero restores and waits until
they are actually gone, releases the lease and then removes its finalizer. Velero restores that belong to someone else
are left in place and do not block deletion.

Restores created by older operator versions only have the deprecated `status.status` field. The controller converts it
into a `Succeeded` condition once and keeps writing `status.status` for older clients.

## Code Entry Points

- The [restore reconciler](../../internal/controller/restore/restoreReconciler.go) defines the stage order for creation
  and deletion; [stageOutcome.go](../../internal/controller/restore/stageOutcome.go) defines how a stage continues,
  waits or fails.
- The [restore state](../../internal/controller/restore/state) collects the backup units of the source backup and
  decides which units to restore.
- [unit_status.go](../../internal/controller/restore/unit_status.go) derives the unit status of the restore from the
  restore state and the Velero restores.
- The [Velero restore logic](../../internal/provider/velero/restore.go) creates, observes and deletes the Velero restores.
- [scale.go](../../internal/controller/restore/scale.go) scales the workloads down and up again.
  [cleanup.go](../../internal/cleanup/cleanup.go) handles the deletion of the resources to be restored.

## Acceptance Tests

The restore specs in [`specs`](../../specs) are destructive: they clean up the `ecosystem` namespace. Run them only
against a disposable cluster, with `K8S_TEST_CLUSTER_KUBECONFIG` pointing to exactly one kubeconfig file:

```bash
K8S_TEST_CLUSTER_KUBECONFIG=/absolute/path/to/kubeconfig make acceptance-test-restore
```

The cluster must meet the following requirements:

- At least one component owns resources labeled `k8s.cloudogu.com/backup-scope`, so that the backup contains a
  component unit.
- No deployment still carries the label `k8s.cloudogu.com/restore-scaledown-replicas` from an aborted restore.
  Otherwise, the specs fail immediately and the label has to be removed manually first.

The timeout spec does not need an adjusted `RESTORE_TIMEOUT_MINUTES`, it moves `status.startTimestamp` into the past.
It scales Velero to 0 as soon as the first Velero restore appears and then needs at least one unfinished unit. The
cluster should therefore produce at least two backup units, ideally including a large one (e.g. with `lop-idp`). If all
units have already finished, the spec aborts with a corresponding message.
