# k8s-backup-operator Changelog
All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]
### Added
- [#174] (WIP) Create backups with backup units
  - [#181] Backup state collector
  - [#192] Fail backups whose excluded dogus or components are not installed (or are v2 dogus)
  - Back up and clean up `ServiceAccountProducers` of components with the label `k8s.cloudogu.com/backup-scope` in the components unit
  - [#211] Restore backup units one after another, each by its own Velero restore
  - [#216] Annotate the `ServiceAccountRequests` of restored dogus and components with
    `k8s.cloudogu.com/deletion-policy: keep-service-account` before the cleanup, so that their accounts are kept
  - [#226] Write the status of the restored units with the metadata of the backup (dogu and component versions,
    FQDN, domain, blueprint ID, backup coverage) and the new `status.restoreCoverage` to the restore;
    for a legacy backup only the blueprint ID and both coverages (always `full`)
  - [#226] Write the blueprint ID and both coverages (always `full`) once to terminal restores of an older operator
    version as well; the blueprint ID stays empty if their backup no longer exists

### Changed
- [#174] (WIP) Create backups with backup units
  - [#175] Update dogu-lib to v3.3.0
  - [#175] Update backup-lib to v1.10.0
    - Switch to controller-runtime client
  - [#175] Use go 1.27.3 and update go dependencies
  - Transition to mockery v3
  - [#177] Do not sync unit backups with label `k8s.cloudogu.com/backup` to avoid errors during backup unit implementation.
  - [#182] Rename `ensureBackupSetup` to `ensureBackupMetada` and only write labels and the finalizer to the Cloudogu Backup resource with it.
      - Other information like the Dogu versions or the Blueprint-ID will be gathered by later steps.
  - [#184] Before starting backups check if backup units from other backups are running.
  - [#188] Check unit backups too when deleting orphaned cloudogu backups.
  - [#193] Wait for unit backups to be completed and write status & conditions
  - [#206] Collect the restore state before the cleanup and only clean up the dogus and components that are restored.
  - [#209] **Breaking:** Scale down only the workloads of the restored dogus and components, selected by
    `k8s.cloudogu.com/dogu.name` and `k8s.cloudogu.com/component.name`. The label
    `k8s.cloudogu.com/restore-scaledown-scope` has no effect anymore.
  - [#215] Wait for restore completion with units.
  - [#219] Delete the Velero restores of all units when a restore is deleted.
  - [#221] Scale the workloads up and deactivate the maintenance mode even if a provider restore failed, so that the
    system is accessible for an analysis. The restore fails afterward.
  - [#221] Limit a restore to `RESTORE_TIMEOUT_MINUTES` (chart value `restore.timeoutMinutes`, default: 60), measured
    from the new `status.startTimestamp` that is set once the restore holds the lease. After it expired, neither an
    unready Velero, undecided Velero restores nor unready workloads are awaited anymore. Undecided Velero restores
    are deleted, so that they cannot run later on. Once the ecosystem was
    touched, the workloads are recovered and the maintenance mode is deactivated before the restore fails.

## [v3.5.1] - 2026-09-22
### Changed
- [#168] Update kubectl to fix CVE-2026-31789

## [v3.5.0] - 2026-09-21
### Added
- [#166] Check that the backup provider's deployment has at least one ready replica before a backup or a restore
  starts. Backups and restores wait with `Prepared=False` while Velero is not running.
- [#166] Check the backup to be restored before a restore scales down and cleans up the ecosystem. A restore fails
  without touching the ecosystem when the named backup is missing or not finished.
- [#166] Add the environment variable `PROVIDER_DEPLOYMENT_NAME` (chart value `provider.deploymentName`,
  default `velero`) naming the backup provider's deployment in the operator's namespace.
  
### Changed
- [#166] Restrict the operator's cleanup permissions to the resources it actually deletes (dogus, configmaps,
  secrets, persistentvolumeclaims) and move them from a cluster-wide `ClusterRole`/`ClusterRoleBinding` to a
  namespaced `Role`/`RoleBinding`. Workload scaling permissions moved into a dedicated
  `workload-scale-role`. 

## [v3.4.0] - 2026-09-08
### Added
- [#119, #125, #129] Add detailed status conditions and Kubernetes events for `Backup`, `Restore`, and
  `BackupSchedule` resources, as well as condition transition metrics for backups and restores. The legacy backup and
  restore status fields continue to be updated for compatibility.
- [#119, #129] Coordinate backup and restore operations within a namespace. If another operation is already running,
  subsequent operations wait instead of modifying the EcoSystem at the same time.

### Changed
- [#119] Cancel a backup once `retryTimeLimit` has expired, even while the provider backup is still running, so that
  maintenance mode and the backup lease are released on schedule. The abandoned provider backup is deleted as soon as
  it terminates, because its data may be inconsistent; the `Backup` resource is kept as failure history. A backup
  started shortly after a canceled one waits for the abandoned provider backup and may therefore time out as well.
- [#119, #129] Rework backup and restore handling into non-blocking, idempotent reconciliation workflows.
  - Progress is persisted on the custom resources and the actual cluster and provider state is verified before each
    step.
  - Interrupted operations can continue after an operator restart, crash, temporary error, or missed event without
    starting the entire operation again.
  - Creation, provider observation, workload recovery, finalization, and deletion are reconciled independently. A
    successful result is reported only after the corresponding cleanup and recovery steps have completed.
- [#129] Report a restore as successful only after the additional workloads, that are managed during the restore have
  returned to their desired replica counts and become ready.
- [#119] Continuously synchronize `Backup` resources with their Velero counterparts, including corresponding
  deletions.
- [#125] Continuously reconcile the `CronJob` managed by a `BackupSchedule`, restoring its configured schedule,
  operator image, labels, owner reference, and image pull secrets if they drift.
- [#119] Change the repository structure to follow the
  [recommended Go server project layout](https://go.dev/doc/modules/layout#server-project) and reduce unnecessary
  public visibility of packages.

## [v3.3.4] - 2026-07-24
### Added
- [#123] add german docs translations

### Fixed
- [#127] restore deletion now correctly deletes velero restore custom resource

## [v3.3.3] - 2026-07-10
### Fixed
- [#121] Add NetworkPolicy to allow ingress traffic from prometheus

## [v3.3.2] - 2026-06-11
### Changed
- [#117] Use Backup retry timeout in requeue timing

## [v3.3.1] - 2026-06-03
- [#113] Load backupRetryTimeLimit dynamically on each backup creation

## [v3.3.0] - 2026-05-29
### Changed
- [#113] Store backup retry time via config map

## [v3.2.0] - 2026-04-17
### Changed
- [#111] Restore now cleans up additional backup-scoped resources before recreating them from the backup
  - Workloads that depend on those resources can be labeled for temporary scale-down during restore, and their previous replica count is restored afterwards.

### Fixed
- set retry time limit for backup reconciliation to default 1h (60 minutes)

## [v3.1.0] - 2026-04-14
### Added
- [#104] add a retry time limit for backup reconciliation, default 1h
- [#109] Backup additional resources with the `k8s.cloudogu.com/backup-scope` label key

## [v3.0.3] - 2026-03-26
### Fixed
- [#106] Add missing RBAC for maintenance handling
- [#107] Add imagePullSecrets to cronjobs created from backupschedules to fix image pull errors in airgapped environments

## [v3.0.2] - 2026-03-12
### Changed
- Update version constraint to match latest velero version

## [v3.0.1] - 2026-03-05
### Security
- [#101] Fix Go stdlib CVE-2025-68121

## [v3.0.0] - 2026-02-27
> [!IMPORTANT]
> Breaking change!
> New compatible versions of k8s-service-discovery and k8s-ces-assets are required.

### Changed
- [#99] Write maintenance mode to special `maintenance` ConfigMap
    - Previously, the maintenance mode was stored in the global config,
      which caused Dogus to restart unnecessarily.

## [v2.2.3] - 2026-01-28
### Removed
- [#97], [#89] Backup & restore of owner references
  - This is not needed anymore, because we only back up Dogu-specific data.
    The dogu-operator is able to restore owner references itself now.

## [v2.2.2] - 2026-01-22
### Changed
- [#93] Update backup documentation
- [#95] Enhance error handling when fetching resources in the backup and restore process.

## [v2.2.1] - 2025-12-18
### Fixed
- [#91] Make kubectl image configurable and fix image not found error in airgapped environments.

## [v2.2.0] - 2025-12-12
### Added
- [#87] Add metrics for backups and restores.

## [v2.1.0] - 2025-11-21
### Changed
- [#85] Save backup metadata in annotations also on velero backups.
  - This enables restoring backups in "new" clusters when using the Admin-UI.

### Fixed
- [#85] deleting backups.
- [#85] adding finalizer to synchronized backups from velero-backups.

## [v2.0.0] - 2025-11-07

*Breaking Change ahead!*
> Backups now only contain dogu-related data & config.

### Changed
- [#79] Only cleanup dogus before restoring
- [#80] Backups now only contain the following:
  - Dogus, Configmaps, Secrets and PVCs

## [v1.6.0] - 2025-09-03
### Changed
- [#71] Move backup CRDs into k8s-backup-lib

## [v1.5.0] - 2025-07-17
### Added
- [#69] add metadata mapping for logLevel

## [v1.4.7] - 2025-07-11
### Changed
- [#67] Enhanced documentation and integrated other sources

## [v1.4.6] - 2025-06-26
### Fixed
- [#65] Empty namespace when creating synced backups caused error

## [v1.4.5] - 2025-06-06
### Changed
- [#63] Update version constraint to match latest velero version

## [v1.4.4] - 2025-06-05
### Changed
- [#61] Update velero dependency
- [#61] Restore status only for resources in group k8s.cloudogu.com

## [v1.4.3] - 2025-05-14
### Changed
- [#57] Update k8s-io-libs to v0.33.0

## [v1.4.2] - 2025-05-13
### Fixed
- [#59] Restore of an old ecosystem-certificate could make the ecosystem unavailable
### Changed
- [#59] Exclude ecosystem-certificate from cleanup

## [v1.4.1] - 2025-05-08
### Fixed
- [#54] Restore of the velero deployment disrupted the restore
  - Previously, the Velero deployment would get restored as well,
    which caused disruptions of the restore if the deployment is different
    from the one in the backup.
- [#56] Cleanup of backup components lead to errors after restore
  - This is because the component operator would detect a downgrade, which is not allowed.
    Or worse, an upgrade during the restore operation would cause it to fail.
### Changed
- [#54] Exclude all resources with label `k8s.cloudogu.com/part-of: backup` from restores.
- [#56] Exclude all backup-related components from cleanup when restoring.

## [v1.4.0] - 2025-05-07
### Added
- [#50] Exclude resources in cleanup before restore

## [v1.3.4] - 2025-04-30

### Changed
- [#51] Set sensible resource requests and limits

## [v1.3.3] - 2025-04-10
### Fixed
- [#44] Fixed resource ownerReferences after a restore of a previous backup
  - subsequently, this fixes the failure to fully delete some resources after a restore

## [v1.3.2] - 2025-04-03
### Fixed
- [#46] Fixed endless loop of reconciles because the image was not set in update manager and difference comparison 
  did not check the cron job provider correctly
- [#46] Fixed missing CronJobs apiGroup in RBACs
- [#46] Add a waiting routine to fix race condition while deleting and restoring resources

### Added
- [#47] Add additional print columns and aliases to CRDs

## [v1.3.1] - 2024-12-19
### Fixed
- [#42] Removed unnecessary rbac proxy to fix CVE-2024-45337

## [v1.3.0] - 2024-12-05
### Added
- [#40] Add NetworkPolicy to deny all ingress traffic

## [v1.2.0] - 2024-11-29
### Changed
- [#37] Refactor rbac permissions to be more clear and better match the use cases

### Removed
- [#37] Leader election and leader election rbac permissions
- [#37] Metrics rbac permissions

### Fixed
- Do not abort restore when maintenance mode cannot be activated

## [v1.1.1] - 2024-10-29
### Fixed
- [#35] Use correct helm dependency constraint for `backup-operator-crd`.

## [v1.1.0] - 2024-10-28
### Changed
- [#33] Make imagePullSecrets configurable via helm values and use `ces-container-registries` as default.

## [v1.0.0] - 2024-10-18
### Changed
- [#31] Use cluster native config instead of the etcd.

## [v0.11.0] - 2024-09-18
### Changed
- [#29] Relicense to AGPL-3.0-only

## [v0.10.1] - 2024-01-10
### Fixed
- [#27] Added missing watch permission for statefulsets.
  - This is used when waiting for the etcd on maintenance switch.

### Changed
- [#14] Updated docs for installing and configuring `k8s-longhorn` and `k8s-velero`.

## [v0.10.0] - 2023-12-19
### Added
- [#23] Added docs for installing the operator in an existent Cloudogu EcoSystem and on an empty cluster.

### Fixed
- Fix value of label `k8s.cloudogu.com/part-of` in helm template do avoid deletion in cleanup process.

## [v0.9.0] - 2023-12-08
### Added
- [#14] Patch template for mirroring this component and its images
### Changed
- [#17] Replace create-backup-script with an operator subcommand.
  This way, the backup schedule cron job can use the same image as the operator.
- [#15] Delete kustomize structure and hold the operator yaml files just in a helm chart.

## [v0.8.0] - 2023-12-04
### Added
- [#19] Sync backup list with provider on operator startup

## [v0.7.0] - 2023-11-30
### Added
- [#13] Sync completed (velero) backups with backup CRs after a restore has finished

## [v0.6.0] - 2023-11-22
### Added
- [#11] Automated deletion of Backups via various retention strategies.

## [v0.5.0] - 2023-11-09
### Added
- [#8] Functionality to schedule backups via a `BackupSchedule` Resource

## [v0.4.0] - 2023-10-25
### Added
- [#7] Functionality to restore a backup to the namespace where the backup-operator is deployed
    - Before the restore is applied, resources in this namespace which are irrelevant to the backup process are removed to provide a clean slate
    - Currently, only the velero provider is supported

## [v0.3.0] - 2023-10-06
### Added
- [#3] Functionality to create a backup from the namespace where the backup-operator is deployed
  - Velero is used as a first provider.

## [v0.2.0] - 2023-10-05
### Added
- [#4] Add CRD-Release to Jenkinsfile

## [v0.1.0] - 2023-09-05

Initial release
