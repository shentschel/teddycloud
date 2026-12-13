# TeddyCloud-Next wieder aufnehmen

Die bisherige Automation teddycloud-next-pi-start wurde auf Nutzerwunsch gelöscht. Diese Datei ist eine Arbeitsanweisung für die Wiederaufnahme nach einem ausdrücklichen Nutzerauftrag.

## Letzter Stand

- Repository: teddycloud. Arbeitsordner: pi11-t. Beide liegen neben diesem Ablageordner.
- Arbeitsbranch: work/pi11-t-public. Integrationsbranch: docs/pi-00-r-charter.
- Veröffentlichte Basis auf beiden Branches: ab9d04ef31469bf992ce98a5e37263f5ca30f75d. Next-CI 48982055013 war grün.
- PI‑11/T ist offen. Der letzte Subagent erreichte das Nutzungslimit. Fünf lokale Änderungen enthalten die verbleibenden Kaltstart- und Rückstau-Zeitprofile, Nachweise für unabhängige Aufrufe während des Shutdowns, zusätzliche Prüfungen zur Bereinigung sensibler Angaben und den Review. Der Review protokolliert lokale Testergebnisse. Die abschließende Prüfung durch die Orchestrierung, Commit, Push und CI für den neuen Commit stehen aus.
- pi-11-t-closeout.patch enthält alle fünf Änderungen. SHA-256: 43BCE9F6C2A86D67B3679B1697B1A61BD30A513CA41695A4118E8EC4EEBCFDCB. Der Patch wurde mit git apply --cached --check gegen die unveränderte Basis geprüft. Bei intaktem Arbeitsordner die vorhandenen Änderungen übernehmen. Nur bei fehlenden Änderungen den Patch auf derselben sauberen Basis anwenden.
- pi-automation-state.private.json ist eine lokale Sicherung der ignorierten Statusdatei. Ihr In-progress-Eintrag ist historisch. Bei der Wiederaufnahme zuerst feststellen, ob ein früherer Auftrag noch läuft oder abgeschlossen ist. Die Datei enthält private Angaben und gehört außerhalb der Git-Historie.

## Arbeitsplan

1. Branch, Patch und beide Live-Nutzungsfenster samt Reset prüfen. Den Review mit dem PI‑11-Plan und F1 abgleichen, fehlende Nachweise nachholen und bereits belegte Prüfungen wiederverwenden.
2. Nach Freigabe und Validierung committen und auf Arbeits- und Integrationsbranch ohne Deployment veröffentlichen. Die CI für genau diesen Commit erfassen. PI‑11/T erst nach vollständiger Abnahme und erfolgreicher CI als abgeschlossen vermerken.
3. Die weiteren autorisierten Schritte stehen in docs/architecture/teddycloud-next-pi-roadmap.md. PI‑11-Plan, Vertrag und Review liegen unter docs/architecture/pi. Die Modellzuordnung steht in docs/architecture/task-model-routing.md.
4. Bei Wiederaufnahme auf Wunsch genau eine Automation in diesem Chat anlegen. Regulär alle sechs Stunden, alle 15 Minuten ausschließlich bei gespeicherter laufender oder wartender CI. Pro Automationslauf höchstens eine CI- und eine Live-Nutzungsprüfung. Nach terminaler CI genau eine Kontierungs-Folgemessung frühestens 15 Minuten nach der unmittelbaren Messung. Bei unzureichendem Wochenbudget für den nächsten kompletten Auftrag kurz nach dem tatsächlichen Reset fortsetzen und auf sechs Stunden zurückstellen.
5. Höchstens drei Aufträge pro Fünf-Stunden-Fenster und die Sprintobergrenze von 1,9 Fünf-Stunden-Budgets einhalten. Pro Auftrag genau einen Subagenten mit begrenztem Kontext einsetzen. Beide Nutzungsfenster bis höchstens 95 Prozent einschließlich Orchestrierung, Veröffentlichung, CI und Nachlauf verwenden. Keine doppelte Vollprüfung oder unnötige CI-Wiederholung. Arbeit und Nachweise erst nach verifizierter Integration bereinigen. Keine Mainline-Zusammenführung mit Deployment-Nebenwirkung oder History-Rewrite ohne konkrete Freigabe.
