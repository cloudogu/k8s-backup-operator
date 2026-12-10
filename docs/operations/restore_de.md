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

## Timeout eines Restores

Ein Restore darf höchstens `restore.timeoutMinutes` (Helm-Value, Umgebungsvariable `RESTORE_TIMEOUT_MINUTES`,
Standard: 60 Minuten) dauern. Gemessen wird ab dem Start des Restores (`status.startTimestamp`); das Warten auf ein
laufendes Backup oder einen anderen Restore zählt nicht mit. Ist Velero bis dahin nicht bereit, schlägt der Restore fehl,
ohne das System anzufassen. Laufen die Velero-Restores oder das Hochfahren der Workloads beim Ablauf noch, skaliert der
Operator die Workloads trotzdem wieder hoch, schaltet den Wartungsmodus aus und der Restore schlägt fehl. So bleibt das System erreichbar und der Fehler
kann analysiert werden. Dauern Restores regulär länger, z. B. wegen großer Volumes oder Datenbank-Migrationen beim
Start der Dogus, sollte der Wert erhöht werden.

## Backup nach einem Restore starten

Ein während dieses Restores erstelltes Backup wartet und startet erst, nachdem der Restore-Vorgang abgeschlossen ist.
Dies garantiert jedoch nicht, dass das gesamte Cloudogu EcoSystem und alle PVCs bereit sind. Ein unmittelbar danach
gestartetes Backup kann daher teilweise fehlschlagen. Unter
[Backup unmittelbar nach einem Restore starten](./backup_de.md#backup-unmittelbar-nach-einem-restore-starten) sind das
empfohlene Vorgehen und die Begründung für dieses Verhalten beschrieben.
