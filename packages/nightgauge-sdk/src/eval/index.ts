/**
 * Cross-Model Skill Evaluation Harness — public surface.
 *
 * @see Issue #3814 - Build a cross-model skill evaluation harness
 * @see docs/SKILL_EVALUATION.md
 */

export {
  EVAL_SCHEMA_VERSION,
  MODEL_TIERS,
  MODEL_TIER_VERSION_LABELS,
  PIPELINE_SKILLS,
  EVAL_SKILLS,
  ModelTierSchema,
  EvalAssertionSchema,
  EvalScenarioSchema,
  EvalVerdictSchema,
  EvalModeSchema,
  AssertionFailureSchema,
  EvalCellResultSchema,
  EvalRunReportSchema,
  EvalRecordSchema,
  type EvalAssertion,
  type EvalAssertionType,
  type EvalScenario,
  type EvalVerdict,
  type EvalMode,
  type AssertionFailure,
  type EvalCellResult,
  type EvalRunReport,
  type EvalRecord,
} from "./schemas.js";

// Re-export ModelTier so consumers can import it from the eval surface.
export type { ModelTier } from "../analysis/AutoModelSelector.js";

export { evaluateAssertions, type ModelOutput, type AssertionEvaluation } from "./assertions.js";

export {
  MockModelRunner,
  LiveClaudeModelRunner,
  isLiveModeEnabled,
  type EvalModelRunner,
  type MockFixture,
  type MockFixtureMap,
  type SpawnFn,
  type LiveClaudeModelRunnerOptions,
} from "./modelRunner.js";

export { SkillEvalHarness, type SkillEvalHarnessRunOptions } from "./SkillEvalHarness.js";

export {
  EvalRecorder,
  DEFAULT_EVAL_RECORDS_DIR,
  reportToRecords,
  serializeReport,
  parseRecords,
  type RecordWriter,
  type EvalRecorderOptions,
  type EvalDiff,
  type EvalDiffEntry,
} from "./EvalRecorder.js";

export {
  loadScenarios,
  loadFixtures,
  parseScenario,
  defaultDirReader,
  DEFAULT_SCENARIOS_DIR,
  DEFAULT_FIXTURES_DIR,
  type DirReader,
} from "./loader.js";

export { loadEvalTasks, parseEvalTask, DEFAULT_TASKS_DIR } from "./taskLoader.js";

export {
  controlContentHash,
  verifyRegisteredHash,
  verifyControlIssue,
  ghIssueFetcher,
  type ControlIssueContent,
  type IssueFetcher,
} from "./controlTask.js";

// ---------------------------------------------------------------------------
// Model Evaluation & Benchmarking System (model-eval lane) — see
// docs/decisions/011-model-eval-system.md and Issue #4168.
// ---------------------------------------------------------------------------
export {
  MODEL_EVAL_SCHEMA_VERSION,
  MIN_HONEST_SCHEMA_VERSION,
  BASELINE_PROMPT_VARIANT,
  PROVIDERS,
  ProviderSchema,
  EFFORT_LEVELS,
  REASONING_EFFORT_LEVELS,
  REASONING_EFFORT_ALTERNATION,
  EffortLevelSchema,
  REASONING_LEVELS,
  ReasoningLevelSchema,
  TokenRatesSchema,
  PromptLengthTierSchema,
  ModelDescriptorSchema,
  QUALITY_DIMENSIONS,
  QualityDimensionNameSchema,
  QualityDimensionScoreSchema,
  RubricCriterionSchema,
  EvalRubricSchema,
  EvalScoreSchema,
  JOB_CLASSES,
  JobClassSchema,
  DifficultySchema,
  EvalFixtureRefSchema,
  EvalSourceIssueSchema,
  EvalPassCriteriaSchema,
  CheckCommandSchema,
  EvalTaskSchema,
  EvalMatrixCellSchema,
  TokenUsageSchema,
  GateResultSchema,
  ModelEvalCellResultSchema,
  EvalRunSummarySchema,
  EvalRunSchema,
  ModelEvalRecordSchema,
  type Provider,
  type EffortLevel,
  type ReasoningLevel,
  type TokenRates,
  type PromptLengthTier,
  type ModelDescriptor,
  type QualityDimensionName,
  type QualityDimensionScore,
  type RubricCriterion,
  type EvalRubric,
  type EvalScore,
  type JobClass,
  type Difficulty,
  type EvalFixtureRef,
  type EvalSourceIssue,
  type EvalPassCriteria,
  type CheckCommand,
  type EvalTask,
  type EvalMatrixCell,
  type TokenUsage,
  type GateResult,
  type ModelEvalCellResult,
  type EvalRunSummary,
  type EvalRun,
  type ModelEvalRecord,
  BehaviorSchema,
  PropensitySchema,
  PropensityLevelSchema,
  ThinkingDisableLimitSchema,
  PROPENSITY_LEVELS,
  THINKING_DISABLE_NEVER,
  type Behavior,
  type Propensity,
  type PropensityLevel,
  type ThinkingDisableLimit,
  // Orthogonal axis fields (registry-axis-schema, epic #567 / #578)
  TRANSPORTS,
  TransportSchema,
  RATE_PROVENANCES,
  RateProvenanceSchema,
  TransportFactsSchema,
  type Transport,
  type RateProvenance,
  type TransportFacts,
} from "./modelEvalSchemas.js";

export {
  MODEL_REGISTRY,
  RegistryFileSchema,
  activeModels,
  getModelDescriptor,
  withSuccessors,
  resolveModelForAdapter,
  providerForAdapter,
  providerFor,
  isLocalProvider,
  isLocalBaseUrl,
  isLocalEndpoint,
  isLocalModel,
  isOllamaCloudModel,
  type LocalEndpoint,
  parseOpenCodeModel,
  dispatchModelFor,
  type OpenCodeModel,
  type DispatchModelResult,
  isKnownModel,
  computeCostUsd,
  computeRequestsCostUsd,
  isAggregateCostFloor,
  ratesForProviderTier,
  type ProviderTierRates,
  getModelBehavior,
  getModelPropensity,
  thinkingDisableConflict,
  assertEffortLevelsMatchAuthority,
  assertTransportRatesCarryProvenance,
  type TokenCounts,
} from "./modelRegistry.js";

export {
  ModelEvalRunner,
  CellExecutionError,
  resolveSweepEfforts,
  mapWithConcurrency,
  type CellSweepTelemetry,
  type SweepOptions,
  type EvalWorkspace,
  type WorkspaceProvider,
  type CellExecution,
  type EvalCellExecutor,
  type ModelEvalRunOptions,
} from "./modelEvalRunner.js";

export {
  PipelineCellExecutor,
  refusePipelineRun,
  cellConfigYaml,
  telemetryFromRecord,
  historyRunRecordReader,
  latestRunRecord,
  type PipelineRunFn,
  type PipelineRunResult,
  type PipelineRunRecord,
  type RunRecordReader,
  type RunTelemetry,
  type PipelineCellExecutorOptions,
} from "./pipelineCellExecutor.js";

export {
  scoreCell,
  computeCorrectness,
  computeAutomatedScore,
  aggregateJudge,
  runJudgeWithReliabilityGuard,
  JOB_CLASS_WEIGHTS,
  type ScoreWeights,
  type AutomatedBaseline,
  type AutomatedMetrics,
  type JudgeDimensionScore,
  type EvalJudgeVerdict,
  type EvalJudge,
  type ReliabilityGuardOptions,
  type ScoreCellInput,
} from "./qualityScorer.js";

export {
  StageMatrixRowSchema,
  StageMatrixSkipReasonSchema,
  redactSecrets,
  supportedControlsFor,
  planAdapterCells,
  rowsFromRecord,
  runStageMatrix,
  toJsonl,
  renderMarkdownTable,
  type StageMatrixRow,
  type StageMatrixSkipReason,
  type AdapterProbe,
  type AdapterProbeResult,
  type AdapterCellPlan,
  type StageMatrixRunFn,
  type StageMatrixRecordReader,
  type StageMatrixOptions,
} from "./stageMatrix.js";

export {
  WorktreeWorkspaceProvider,
  PRE_PUSH_GUARD,
  sweepBranchName,
  defaultExec,
  type ExecFn,
  type ExecResult,
  type WorktreeWorkspaceOptions,
} from "./worktreeWorkspace.js";

export {
  buildMatrix,
  runEvalSuite,
  evalRunToRecords,
  serializeEvalRun,
  formatComparisonMatrix,
  computeVariantDeltas,
  formatVariantDeltas,
  DEFAULT_MODEL_EVAL_RECORDS_DIR,
  type RunEvalSuiteOptions,
  type VariantDelta,
} from "./evalSuite.js";

export {
  PromptVariantSchema,
  VariantReplacementSchema,
  applyPromptVariant,
  resolveVariant,
  loadPromptVariants,
  type PromptVariant,
  type VariantReplacement,
} from "./promptVariants.js";

export {
  LiveCellExecutor,
  defaultCliSpawn,
  type LiveCellExecutorOptions,
  type CliSpawnFn,
  type CliSpawnResult,
} from "./liveCellExecutor.js";

export {
  parseClaudeResult,
  maybeResolveEvalAdapterProfile,
  resolveEvalAdapterProfile,
  resolveEvalAdapterProfileForAdapter,
  claudeEvalProfile,
  codexEvalProfile,
  geminiEvalProfile,
  copilotEvalProfile,
  lmStudioEvalProfile,
  type EvalAdapterProfile,
  type SpawnTelemetry,
} from "./evalAdapters.js";

export {
  LiveClaudeJudge,
  extractJudgeVerdict,
  DEFAULT_JUDGE_MODEL,
  type LiveClaudeJudgeOptions,
  type SourceFile,
} from "./liveJudge.js";

export {
  emitEvalRun,
  resolveEvalEmitConfig,
  EvalEmitError,
  DEFAULT_PLATFORM_URL,
  EVAL_INGEST_PATH,
  type EvalEmitConfig,
  type EvalEmitConfigSources,
  type EvalIngestResult,
  type IngestRejection,
  type EmitEvalRunOptions,
  type FetchLike,
} from "./platformEmit.js";

export {
  EvalRoutingAdvisor,
  ROUTING_MODES,
  pickForMode,
  thinkingStateOf,
  type RoutingMode,
  type Confidence,
  type ThinkingState,
  type AdviceBackoff,
  type EnvelopeStats,
  type Recommendation,
  type AdvisorOptions,
} from "./routingAdvisor.js";

// The one TS band-order declaration + the selection query over the registry
// axes (selection-query cutover, #581 / spike #568 §4).
export {
  TIER_BANDS,
  TIER_BANDS_STRONGEST_FIRST,
  TIER_BAND_ALTERNATION,
  isTierBand,
  type TierBand,
} from "./tierBands.js";

// Band-strength classification of recorded model references (#582) — the
// registry-resolving replacement for band-substring telemetry matchers.
export { strongestBand, isLightweightModel, isHeavyweightModel } from "./bandStrength.js";

export {
  candidateLadder,
  resolveBandEnvelope,
  escalationLadder,
  eligibleBand,
  applyExclusions,
  NO_EXCLUSIONS,
  ESCALATION_CEILING_BAND,
  type EnvelopeRung,
  type Exclusions,
} from "./selectionQuery.js";

// Routing-advice data file — the advisor→resolver handoff (#581, spike §4.2).
export {
  ROUTING_ADVICE_SCHEMA_VERSION,
  ROUTING_ADVICE_RELATIVE_PATH,
  ThinkingStateSchema,
  RoutingAdviceEntrySchema,
  RoutingAdviceFileSchema,
  buildRoutingAdvice,
  writeRoutingAdvice,
  readRoutingAdvice,
  pickAdvice,
  type RoutingAdviceEntry,
  type RoutingAdviceFile,
} from "./routingAdvice.js";

// Regression scenarios generated from skill-caused diagnoses (#1287).
export {
  NON_ANSWER_SENTINEL,
  CAUSE_KINDS,
  SkillRegressionSchema,
  ScenarioDiagnosisSchema,
  skillIdPrefix,
  generateScenarioFromDiagnosis,
  verifyGeneratedScenario,
  generateScenarioFromInput,
  type SkillRegression,
  type ScenarioDiagnosis,
  type GeneratedScenario,
  type GenerationCheck,
  type GenerationStatus,
  type GenerationReport,
} from "./scenarioFromDiagnosis.js";

// Effort report and effort_default recommendation over control sweeps (#2119).
export {
  EFFORT_SWEEP_SUITE,
  DEFAULT_EFFORT_TOLERANCE,
  DEFAULT_EFFORT_MIN_SAMPLES,
  parseSweepRecords,
  aggregateEffortCells,
  recommendEffort,
  buildEffortReport,
  formatEffortReport,
  buildEffortDefaultPatch,
  type EffortCell,
  type EffortRecommendation,
  type EffortRecommendationStatus,
  type EffortRecommendationOptions,
  type ModelComparison,
  type EffortReport,
  type BuildEffortReportOptions,
} from "./effortReport.js";
