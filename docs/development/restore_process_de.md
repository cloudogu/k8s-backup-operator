# Restore-Prozess

Ein CES-Restore stellt ein CES-Backup im Namespace wieder her. Der Restore-Controller ermittelt, welche Backup-Units des
Backups wiederhergestellt werden, und erstellt für jede Unit ein entsprechendes Velero-Restore.
`ProviderSucceeded` fasst die Ergebnisse der Units zusammen. Mit `spec.excludedDogus`, `spec.excludedComponents` und den
Optionen des Restores können nur ausgewählte Teile des Backups wiederhergestellt werden. Ein älteres Backup ohne Units
wird als Ganzes durch ein einzelnes Velero-Restore mit dem gleichen Namen des CES-Restores wiederhergestellt.

Der Controller arbeitet in Stages: Jeder Reconcile führt die Stages der Reihe nach aus, bis eine davon das Restore
schreibt, warten muss oder fehlschlägt. Conditions halten den Fortschritt fest, führend bleiben aber immer die
Ressourcen im Cluster. Ein neu gestarteter Operator setzt deshalb dort fort, wo der vorherige Lauf aufgehört hat.
Anders als der Backup-Controller beobachtet der Restore-Controller auch seine eigenen Velero-Restores. Deren
Phasenwechsel lösen den nächsten Reconcile direkt aus. Zeitgesteuerte Requeues dienen ab Erstellung der
Velero-Ressourcen in der Regel nur noch als Sicherheitsnetz.

## Ablauf eines Restores

Der gesamte Restore ist durch `RESTORE_TIMEOUT_MINUTES` begrenzt (Standard: 60 Minuten). Gemessen wird ab
`status.startTimestamp`, den der Controller setzt, sobald der Restore das Lease hält. Das Warten auf ein anderes Backup
oder einen anderen Restore zählt also nicht mit.

1. Der Controller initialisiert die Conditions `Succeeded`, `Prepared`, `ProviderSucceeded` und `WorkloadsRecovered`
   mit `Unknown`, setzt Finalizer und Labels und übernimmt das
   [gemeinsame Backup-/Restore-Lease](parallel_access_de.md).
2. Bevor etwas Destruktives passiert, wartet er, bis Velero bereit ist (`Prepared=False`), und prüft, ob sich das
   Backup wie angefordert wiederherstellen lässt: Das Backup muss existieren, die Ausschlüsse müssen dazu passen und die
   wiederherzustellenden Backup-Units müssen verwendbar sein. Außerdem darf kein Velero-Restore mit einem der erwarteten
   Namen unter einem anderen Owner im Cluster liegen. Schlägt eine Prüfung fehl, endet der Restore mit
   `Succeeded=False`.
3. Er aktiviert den Wartungsmodus (Best Effort), schützt die `ServiceAccountRequests` der wiederhergestellten Dogus
   und Components (`k8s.cloudogu.com/deletion-policy: keep-service-account`), löscht die Ressourcen, die
   wiederhergestellt werden, und skaliert danach die Workloads herunter (`Prepared=True`). Das Herunterskalieren folgt
   dem Löschen, damit der Dogu-Operator die Workloads nicht wieder hochskaliert.
4. Er erstellt die Velero-Restores der Units nacheinander: Die nächste Unit startet erst, wenn die vorherige beendet
   ist. Jedes Velero-Restore erhält per Resource-Modifier die Annotation `wasRestored: yes` an den Dogus. Das Ergebnis
   steht in `ProviderSucceeded`.
5. Er skaliert die Workloads wieder hoch, wartet bis sie bereit sind, entfernt die temporären Replica-Labels und
   deaktiviert den Wartungsmodus. Erst dann setzt er `WorkloadsRecovered=True` und `Succeeded=True`, womit das Lease
   frei wird.

Die Vorbereitung läuft nur einmal: Ist `Prepared=True` gesetzt oder existiert ein Velero-Restore, mit diesem Restore
als Owner, werden Vorbereitung und Prüfungen übersprungen.

## Status der Units

Beim Beobachten der Velero-Restores schreibt der Controller zusammen mit `ProviderSucceeded` den Status jeder
wiederhergestellten Unit (`status.globalConfig`, `status.v2Dogus`, `status.dogus`, `status.components`). Der Aufbau
entspricht dem Status des Backups. Ausgeschlossene oder ignorierte Units fehlen. Die Metadaten stammen aus den Labels
und Annotationen der Velero-Backups: Versionen der V2- und V3-Dogus und der Components, FQDN und Domain (nur mit der
Unit `global-config`) sowie `status.blueprintId` und `status.backupCoverage` des Backups. `status.restoreCoverage` ist
`partial`, sobald die Spec Teile des Backups ausschließt oder ignoriert, sonst `full`.

| Velero-Restore der Unit                         | `state`     | `reason`                      |
|-------------------------------------------------|-------------|-------------------------------|
| noch nicht erstellt                             | leer        | `ProviderRestorePending`      |
| `New`                                           | leer        | `ProviderRestorePending`      |
| `Running`                                       | leer        | `ProviderRestoreRunning`      |
| unbekannte Phase                                | leer        | `ProviderRestoreStateUnknown` |
| `Completed`                                     | `Succeeded` | `ProviderRestoreCompleted`    |
| `PartiallyFailed`, `Failed`, `FailedValidation` | `Failed`    | `ProviderRestoreFailed`       |
| beim Timeout abgebrochen oder nie gestartet     | `Failed`    | `ProviderRestoreTimedOut`     |

Bei einem Fehler enthält `message` die Phase, die Anzahl der Fehler und Warnungen sowie den `failureReason` und die
Validierungsfehler des Velero-Restores. `providerRef` verweist auf das Velero-Restore, sobald es existiert. Ein älteres
Backup ohne Units hat keinen Unit-Status, sein `status.restoreCoverage` ist immer `full`.

## Fehler und Löschung

Schlägt der Velero-Restore einer Unit fehl, laufen die übrigen Units trotzdem (Best Effort). Sind alle beendet, setzt
der Controller `ProviderSucceeded=False` und durchläuft die Wiederherstellung der Workloads: Er skaliert sie wieder hoch und deaktiviert den Wartungsmodus, damit man sich
am System anmelden und den Fehler analysieren kann. Erst danach setzt er `Succeeded=False`.

Läuft der Timeout ab, während der Controller noch auf ein bereites Velero wartet, endet der Restore mit
`Succeeded=False` und dem Grund `RestoreTimedOut`, ohne dass das System angefasst wurde. Sind die Velero-Restores beim
Ablauf noch nicht entschieden, z. B. weil Velero nicht mehr läuft, startet er keine weiteren Units, löscht die noch
nicht beendeten Velero-Restores und setzt `ProviderSucceeded=False` mit dem Grund `ProviderRestoreTimedOut`. Das
Löschen verhindert, dass Velero einen wartenden Restore später in das wieder laufende System einspielt. Auf das
tatsächliche Verschwinden wartet er nicht, weil ein nicht laufendes Velero seinen Finalizer nie entfernen würde.
Danach folgt dieselbe Wiederherstellung der Workloads wie bei einem fehlgeschlagenen Velero-Restore.

Sind die Workloads beim Ablauf des Timeouts noch nicht bereit, setzt der Controller `WorkloadsRecovered=False` mit dem
Grund `WorkloadsReadinessTimedOut`. Er entfernt die temporären Replica-Labels trotzdem, deaktiviert den Wartungsmodus
und beendet den Restore mit `Succeeded=False`. Ist zusätzlich ein Velero-Restore fehlgeschlagen, bleibt dieser der Grund
von `Succeeded`.

Da `Succeeded=False` terminal ist, wird das Lease frei und ein anderes Backup oder ein anderer Restore kann starten.
Fehler in anderen Schritten werden mit Backoff wiederholt.

Eine Löschung hat vor dem normalen Ablauf Vorrang. Der Controller löscht seine eigenen Velero-Restores und
wartet, bis sie tatsächlich entfernt sind, gibt das Lease frei und entfernt dann seinen Finalizer. Velero-Restores, die
jemand anderem gehören, bleiben erhalten und blockieren die Löschung nicht.

Restores aus älteren Operator-Versionen haben nur das veraltete Feld `status.status`. Der Controller übernimmt es
einmalig in eine `Succeeded`-Condition und schreibt `status.status` für ältere Clients weiterhin mit.

## Einstieg im Code

- Der [Restore-Reconciler](../../internal/controller/restore/restoreReconciler.go) legt die Reihenfolge der Stages für
  Erstellung und Löschung fest; [stageOutcome.go](../../internal/controller/restore/stageOutcome.go) legt fest, wie eine
  Stage fortsetzt, wartet oder fehlschlägt.
- Der [Restore-Zustand](../../internal/controller/restore/state) sammelt die Backup-Units des Quell-Backups und
  entscheidet, welche Units wiederhergestellt werden.
- [unit_status.go](../../internal/controller/restore/unit_status.go) leitet den Unit-Status des Restores aus dem
  Restore-Zustand und den Velero-Restores ab.
- Die [Velero-Restore-Logik](../../internal/provider/velero/restore.go) erstellt, beobachtet und löscht die
  Velero-Restores.
- [scale.go](../../internal/controller/restore/scale.go) skaliert die Workloads herunter und wieder hoch.
  [cleanup.go](../../internal/cleanup/cleanup.go) übernimmt das Aufräumen der wiederherzustellenden Ressourcen.

## Akzeptanztests

Die Restore-Specs in [`specs`](../../specs) sind destruktiv: Sie räumen den Namespace `ecosystem` auf. Sie dürfen nur
gegen einen Wegwerf-Cluster laufen, wobei `K8S_TEST_CLUSTER_KUBECONFIG` auf genau eine Kubeconfig-Datei zeigt:

```bash
K8S_TEST_CLUSTER_KUBECONFIG=/absolute/path/to/kubeconfig make acceptance-test-restore
```

Der Cluster muss folgende Voraussetzungen erfüllen:

- Mindestens eine Component besitzt Ressourcen mit dem Label `k8s.cloudogu.com/backup-scope`, damit das Backup eine
  Component-Unit enthält.
- Kein Deployment trägt noch das Label `k8s.cloudogu.com/restore-scaledown-replicas` aus einem abgebrochenen Restore.
  Die Specs brechen sonst sofort ab und das Label muss vorher manuell entfernt werden.

Die Timeout-Spec braucht keinen angepassten `RESTORE_TIMEOUT_MINUTES`, sie setzt `status.startTimestamp` in die
Vergangenheit. Sie skaliert Velero auf 0, sobald das erste Velero-Restore erscheint, und braucht danach mindestens eine
noch nicht beendete Unit. Der Cluster sollte deshalb mindestens zwei Backup-Units erzeugen, idealerweise mit einer großen
Unit (z. B. mit `lop-idp`). Sind alle Units bereits beendet, bricht die Spec mit einem entsprechenden Hinweis ab.

