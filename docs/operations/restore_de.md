# Restores ausführen

Eine Ressource analog zu diesem Beispiel muss im Namespace des `k8s-backup-operator` angelegt werden:
```yaml
apiVersion: k8s.cloudogu.com/v1
kind: Restore
metadata:
  name: restore-sample
spec:
  provider: velero # aktuell wird nur velero unterstützt
  backupName: backup-sample # der Name des Backups das eingespielt werden soll
```

Bevor die Wiederherstellung ausgeführt wird,
werden Ressourcen in diesem Namensraum, die für den Sicherungsprozess irrelevant sind, entfernt, um einen sauberen Zustand herzustellen.
Dies ist besonders notwendig
da installierte Dogus, die nicht in der Sicherung enthalten sind, nicht mehr funktionieren würden, weil die Sicherung ihre Datenbank nicht enthält.

## Timeout beim Hochfahren der Workloads

Nach dem Einspielen skaliert der Operator die Workloads wieder hoch und wartet, bis sie bereit sind. Werden sie nicht
innerhalb von `restore.workloadReadinessTimeoutMinutes` (Helm-Value, Umgebungsvariable
`RESTORE_WORKLOAD_READINESS_TIMEOUT_MINUTES`, Standard: 30 Minuten) bereit, schaltet der Operator den Wartungsmodus
trotzdem aus und der Restore schlägt fehl. So bleibt das System erreichbar und der Fehler kann analysiert werden.
Starten Dogus nach einem Restore regulär länger, z. B. wegen Datenbank-Migrationen, sollte der Wert erhöht werden.

## Backup nach einem Restore starten

Ein während dieses Restores erstelltes Backup wartet und startet erst, nachdem der Restore-Vorgang abgeschlossen ist.
Dies garantiert jedoch nicht, dass das gesamte Cloudogu EcoSystem und alle PVCs bereit sind. Ein unmittelbar danach
gestartetes Backup kann daher teilweise fehlschlagen. Unter
[Backup unmittelbar nach einem Restore starten](./backup_de.md#backup-unmittelbar-nach-einem-restore-starten) sind das
empfohlene Vorgehen und die Begründung für dieses Verhalten beschrieben.
