# CLAUDE.md — Arbeitsregeln für dieses Repository

## Pflichtschritte nach jeder Änderung

1. **Generieren** (bei Änderungen an `api/` oder an `+kubebuilder:rbac`-Markern): `make manifests generate`.
   Das kopiert auch CRD und RBAC-Regeln ins Helm-Chart. `helm/longhorn-shepherd/crds/` und `files/`
   nie von Hand ändern.
2. **Testen und linten:** `make test` und `make lint`. `go test ./...` allein reicht nicht, die
   envtest-Tests brauchen die Binaries aus `make test`.
3. **Review vor jedem PR**, der Code, Chart, RBAC, Workflows, Dockerfile oder Abhängigkeiten ändert:
   - Security (`/security-review`).
   - Aus Sicht eines Entwicklers mit mehrjähriger Berufserfahrung: Ist es so in Ordnung, oder sollte etwas
     vereinfacht oder korrigiert werden?
   - Jede neue Annahme über das Verhalten von Longhorn am Quellcode oder im Cluster belegen; Tests, die
     Longhorn nachspielen, beweisen sie nicht.
4. **Doku:** `README.md` anpassen (Policy-Felder, Gründe der `MovePlanned`-Condition, Workflows) und bei
   Chart-Werten `values.yaml` kommentieren; das Chart-README erzeugt `helm-docs`.

## Projektregeln

- Auf `longhorn.io` nur `get`/`list`/`watch`, dazu `patch` auf `volumes` und auf das Setting
  `replica-replenishment-wait-interval` und `delete` auf `replicas`. Geschrieben
  wird nur bei `dryRun: false`.
- Die Entscheidungslogik in `internal/balance` bleibt frei von Seiteneffekten und wird dort getestet.
- Das Repo ist öffentlich: keine IPs, Zugangsdaten, E-Mail-Adressen oder kubeconfig-Inhalte committen.
  Testdaten sind erfunden.
- Cluster nur lesen; Änderungen (auch CRDs) nur auf Verlangen.
- Klein halten: keine Funktionen und Absicherungen, die nicht verlangt sind.

## Commit-Format

[Conventional Commits](https://www.conventionalcommits.org/), Englisch. Der Prefix bestimmt das Release,
sobald Code, Image oder Chart geändert sind (Pfade siehe `.github/workflows/auto-release.yaml`). Reine Doku-,
Test- oder Workflow-Änderungen erzeugen kein Release:

| Prefix | Auswirkung |
|--------|-----------|
| `feat:` | Minor-Release |
| `feat!:` / `BREAKING CHANGE` in der ersten Zeile | Major-Release |
| alle anderen, auch `chore(deps):` | Patch-Release |

## Struktur

```
api/v1alpha1/             CRD-Typen
internal/balance/         Entscheidungslogik (reine Funktion)
internal/controller/      Reconciler und envtest-Tests
cmd/                      Einstiegspunkt
config/                   Kustomize (Entwicklung und Tests)
helm/longhorn-shepherd/   Helm-Chart (Deployment)
docker/Dockerfile         Multi-Stage-Build
.github/                  Workflows
```
