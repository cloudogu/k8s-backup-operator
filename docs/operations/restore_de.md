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
  # optional: Namen der V3-Dogus, die nicht wiederhergestellt werden sollen
  excludedDogus: ["nexus"]
  # optional: Namen der Komponenten, die nicht wiederhergestellt werden sollen
  excludedComponents: ["lop-idp"]
  options:
    ignoreGlobalConfig: false # globale Konfiguration nicht wiederherstellen
    ignoreV2Dogus: false # alle V2-Dogus nicht wiederherstellen
```

Vor der Wiederherstellung löscht der Operator die Dogus und Ressourcen von Component, die wiederhergestellt werden.
Ausgeschlossene Dogus und Components bleiben unverändert. Bei einem Legacy-Backup ohne Units werden alle Dogus gelöscht
(siehe [Ausschließen von Ressourcen](exclude_patterns_for_a_restore_de.md)).

Der Operator stellt die Units nacheinander wieder her, jede durch ein eigenes Velero-Restore. Schlägt eine Unit fehl,
laufen die übrigen weiter und der Restore schlägt am Ende fehl. Die Velero-Restores eines Restores tragen das Label
`k8s.cloudogu.com/restore-source-uid` mit dessen UID:

```bash
kubectl get restores.velero.io -l k8s.cloudogu.com/restore-source-uid=<uid>
```

## Timeout eines Restores

Ein Restore darf höchstens `restore.timeoutMinutes` (Helm-Value, Umgebungsvariable `RESTORE_TIMEOUT_MINUTES`,
Standard: 60 Minuten) dauern. Gemessen wird ab dem Start des Restores (`status.startTimestamp`); das Warten auf ein
laufendes Backup oder einen anderen Restore zählt nicht mit. Ist Velero bis dahin nicht bereit, schlägt der Restore fehl,
ohne das System anzufassen. Laufen die Velero-Restores oder das Hochfahren der Workloads beim Ablauf noch, löscht der Operator
die unbeendeten Velero-Restores, skaliert die Workloads trotzdem wieder hoch, schaltet den Wartungsmodus aus und der Restore schlägt fehl. So bleibt das System erreichbar und der Fehler
kann analysiert werden. Dauern Restores regulär länger, z. B. wegen großer Volumes oder Datenbank-Migrationen beim
Start der Dogus, sollte der Wert erhöht werden.

## Backup nach einem Restore starten

Ein während dieses Restores erstelltes Backup wartet und startet erst, nachdem der Restore-Vorgang abgeschlossen ist.
Dies garantiert jedoch nicht, dass das gesamte Cloudogu EcoSystem und alle PVCs bereit sind. Ein unmittelbar danach
gestartetes Backup kann daher teilweise fehlschlagen. Unter
[Backup unmittelbar nach einem Restore starten](./backup_de.md#backup-unmittelbar-nach-einem-restore-starten) sind das
empfohlene Vorgehen und die Begründung für dieses Verhalten beschrieben.
