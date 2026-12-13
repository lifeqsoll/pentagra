# Compatibility and migrations

This guide records the compatibility checks against the production-readiness baseline `8bc21a6`.

| Existing input or interface | Compatibility behavior | Evidence |
| --- | --- | --- |
| YAML configuration | The configuration fields and example file are unchanged from the baseline. Missing files use conservative defaults; the existing example remains valid. | `configs/config.example.yaml`; `TestLoadMissingDefaultUsesDefaults`; `TestLoadAcceptsExampleConfig` |
| JSON reports | Older reports without the current schema, tool-version, check, or coverage fields remain readable. Missing check data is reported as unknown coverage with a limitation; canonical exports write the current schema. | `TestReportCommandRequiresInputAndExportsRealReport`; `TestGetScanReportNormalizesLegacyUnknownCoverageAndLimitations`; `TestJSONWriterNormalizesLegacyOpenFindingAndDerivesClassification` |
| SQLite databases | Opening a database applies ordered, transactional migrations. Synthetic databases from every prior schema version v1–v6 retain their rows through the current schema; migration failure rolls back and can be retried. | `TestHistoricalSQLiteSchemasMigrateWithoutLosingRows`; `TestMigration7PreservesLegacyScanFindings`; `TestMigration7FailureRollsBackIdentitySchema`; `TestConcurrentOpenAppliesMigrationsOnce` |
| CLI arguments | Existing short profile, target, and scope flags (`-p`, `-t`, `-s`) remain accepted by the orchestrated scan command. | `TestEveryImplementedProfileUsesOrchestratorByDefault` |
| Profile names | All 18 built-in profile IDs from the baseline remain in the current catalog. | `TestBuiltInProfilesLoadFromEmbeddedYAML`; the baseline/current catalog comparison in the production-readiness journal |
| Module identifiers | All 25 built-in module IDs from the baseline remain in the current catalog. | `TestHistoricalBuiltInModuleIDsRemainAvailable`; baseline/current catalog comparison in the production-readiness journal |
| Graph exports | JSON, GraphML, CSV, Mermaid, and DOT export formats and their graph structure remain unchanged from the baseline. | `internal/dashboard/export.go` has no baseline diff; `TestGraphExportsEscapeUntrustedLabelsAndKeepStructure` |
| Dashboard API | Existing route paths remain present; this branch adds the read-only Reports routes. Existing scan, graph, and evidence response contracts retain their established fields. | `internal/dashboard/server.go` route diff adds only Reports paths; `TestDashboardScanAPIIncludesEngagementMetadata`; `TestDashboardReadsPersistedGraphAndRedactsEvidence`; `TestDashboardEvidenceAPIKeepsUnknownCollectionTimeAbsent` |

No incompatible change was identified for these §46 inputs. Existing databases migrate automatically on open, and old report values that cannot be inferred are represented as unknown rather than fabricated. This guide does not claim downgrade compatibility or runtime validation on untested platforms.
