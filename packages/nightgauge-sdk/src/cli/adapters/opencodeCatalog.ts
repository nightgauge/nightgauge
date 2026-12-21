/**
 * OpenCode's provider catalog, as the environment variables it binds to each
 * provider key (ADR-022 § 8).
 *
 * OpenCode loads a catalog provider when any one of its variables is set and
 * reads that provider's credentials from them, so a variable here that reaches
 * a run makes its provider reachable. The OpenCode child-env curation
 * (childEnv.ts) forwards only the dispatched provider's entry, and the
 * adapter's credential check (OpenCodeAdapter.ts) requires one of them for a
 * hosted provider.
 *
 * This is a copy of `openCodeCatalogEnv` in
 * internal/execution/adapters/opencode_catalog_env.go, which is derived from the
 * models catalog pinned for opencode 2.3.2. The drift guard in tests/cli/childEnv.test.ts parses
 * that Go file and fails when the two differ, so change the Go map first and
 * copy it here.
 *
 * @see docs/decisions/022-opencode-multi-provider-adapter.md § 8
 * @see Issue #1637
 */

export const OPENCODE_CATALOG_ENV: Readonly<Record<string, readonly string[]>> = Object.freeze({
  "302ai": ["302AI_API_KEY"],
  abacus: ["ABACUS_API_KEY"],
  abliteratedllm: ["ABLITERATEDLLM_API_KEY"],
  "abliteration-ai": ["ABLIT_KEY"],
  above: ["ABOVE_API_KEY"],
  adaption: ["ADAPTION_API_KEY"],
  adzuki: ["ADZUKI_API_KEY"],
  agentrouter: ["AGENTROUTER_API_KEY"],
  agnes: ["AGNES_API_KEY"],
  "ai-router": ["AI_ROUTER_API_KEY"],
  ai21: ["AI21_API_KEY"],
  aiand: ["AIAND_API_KEY"],
  aigrow: ["AIGROW_API_KEY"],
  aihubmix: ["AIHUBMIX_API_KEY"],
  aimlapi: ["AIMLAPI_API_KEY"],
  ainetcafe: ["AINETCAFE_API_KEY"],
  aipg: ["AIPG_API_KEY"],
  aistupidlevel: ["AISTUPIDLEVEL_API_KEY"],
  aixy: ["AIXY_API_KEY"],
  "aki-io": ["AKI_IO_API_KEY"],
  alibaba: ["DASHSCOPE_API_KEY"],
  "alibaba-cn": ["DASHSCOPE_API_KEY"],
  "alibaba-coding-plan": ["ALIBABA_CODING_PLAN_API_KEY"],
  "alibaba-coding-plan-cn": ["ALIBABA_CODING_PLAN_API_KEY"],
  "alibaba-token-plan": ["ALIBABA_TOKEN_PLAN_API_KEY"],
  "alibaba-token-plan-cn": ["ALIBABA_TOKEN_PLAN_API_KEY"],
  "amazon-bedrock": [
    "AWS_ACCESS_KEY_ID",
    "AWS_SECRET_ACCESS_KEY",
    "AWS_REGION",
    "AWS_BEARER_TOKEN_BEDROCK",
  ],
  ambient: ["AMBIENT_API_KEY"],
  amd: ["AMD_API_KEY"],
  anonrouter: ["ANONROUTER_API_KEY"],
  anthropic: ["ANTHROPIC_API_KEY"],
  anyapi: ["ANYAPI_API_KEY"],
  apiko: ["APIKO_API_KEY"],
  arcee: ["ARCEE_API_KEY"],
  "atomic-chat": ["ATOMIC_CHAT_API_KEY"],
  augure: ["AUGURE_API_KEY"],
  auriko: ["AURIKO_API_KEY"],
  autarcho: ["AUTARCHO_API_KEY"],
  azure: ["AZURE_RESOURCE_NAME", "AZURE_API_KEY"],
  bailing: ["BAILING_API_TOKEN"],
  baseten: ["BASETEN_API_KEY"],
  bee: ["BEE_API_KEY"],
  berget: ["BERGET_API_KEY"],
  blueclaw: ["BLUECLAW_API_KEY"],
  bothub: ["BOTHUB_API_KEY"],
  boundless: ["BOUNDLESS_API_KEY"],
  bumo: ["BUMO_API_KEY"],
  butler: ["BUTLER_API_KEY"],
  byteplus: ["BYTEPLUS_API_KEY"],
  cedarllm: ["CEDARLLM_API_KEY"],
  cerebras: ["CEREBRAS_API_KEY"],
  cheapaimodel: ["CHEAPAIMODEL_API_KEY"],
  "cheapest-token": ["CHEAPEST_TOKEN_API_KEY"],
  cheapllm: ["CHEAPLLM_API_KEY"],
  chutes: ["CHUTES_API_KEY"],
  clarifai: ["CLARIFAI_PAT"],
  claudinio: ["CLAUDINIO_API_KEY"],
  "cline-pass": ["CLINE_API_KEY"],
  cloudcode: ["CLOUDCODE_API_KEY"],
  "cloudferro-sherlock": ["CLOUDFERRO_SHERLOCK_API_KEY"],
  "cloudflare-ai-gateway": [
    "CLOUDFLARE_API_TOKEN",
    "CLOUDFLARE_ACCOUNT_ID",
    "CLOUDFLARE_GATEWAY_ID",
  ],
  "cloudflare-workers-ai": ["CLOUDFLARE_ACCOUNT_ID", "CLOUDFLARE_API_KEY", "CLOUDFLARE_API_TOKEN"],
  cohere: ["COHERE_API_KEY"],
  commandcode: ["CMD_API_KEY"],
  "confidential-ai": ["CONFIDENTIAL_API_KEY"],
  coralbricks: ["CORAL_API_KEY"],
  cortecs: ["CORTECS_API_KEY"],
  crossmodel: ["CROSSMODEL_API_KEY"],
  crusoe: ["CRUSOE_API_KEY"],
  daoxe: ["DAOXE_API_KEY"],
  databricks: ["DATABRICKS_HOST", "DATABRICKS_TOKEN"],
  decisionmodels: ["DECISIONMODELS_API_KEY"],
  deepinfra: ["DEEPINFRA_API_KEY"],
  deepseek: ["DEEPSEEK_API_KEY"],
  digitalocean: ["DIGITALOCEAN_ACCESS_TOKEN"],
  dinference: ["DINFERENCE_API_KEY"],
  dothoosh: ["DOTHOOSH_API_KEY"],
  doubleword: ["DOUBLEWORD_API_KEY"],
  drun: ["DRUN_API_KEY"],
  ebcloud: ["EBCLOUD_API_KEY"],
  echo: ["ECHO_API_KEY"],
  edenai: ["EDENAI_API_KEY"],
  empiriolabs: ["EMPIRIOLABS_API_KEY"],
  engy: ["ENGY_API_KEY"],
  entrim: ["ENTRIM_API_KEY"],
  evroc: ["EVROC_API_KEY"],
  ezkielyna: ["EZKIELYNA_API_KEY"],
  fastrouter: ["FASTROUTER_API_KEY"],
  fiftyx: ["FIFTYX_API_KEY"],
  "fireworks-ai": ["FIREWORKS_API_KEY"],
  fortytwo: ["FORTYTWO_API_KEY"],
  freemodel: ["FREEMODEL_API_KEY"],
  frequency: ["FREQUENCY_API_KEY"],
  friendli: ["FRIENDLI_TOKEN"],
  frogbot: ["FROGBOT_API_KEY"],
  gisoo: ["GISOO_API_KEY"],
  "github-copilot": ["GITHUB_TOKEN"],
  gitlab: ["GITLAB_TOKEN"],
  gmicloud: ["GMICLOUD_API_KEY"],
  google: ["GOOGLE_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY", "GEMINI_API_KEY"],
  "google-vertex": [
    "GOOGLE_VERTEX_PROJECT",
    "GOOGLE_VERTEX_LOCATION",
    "GOOGLE_APPLICATION_CREDENTIALS",
  ],
  graphn: ["GRAPHN_API_KEY"],
  greenpt: ["GREENPT_API_KEY"],
  groq: ["GROQ_API_KEY"],
  helicone: ["HELICONE_API_KEY"],
  hetzner: ["HETZNER_API_KEY"],
  hopper: ["HOPPER_API_KEY"],
  "hostinger-router": ["HOSTINGER_ROUTER_API_KEY"],
  "hpc-ai": ["HPC_AI_API_KEY"],
  "huawei-maas": ["MAAS_API_KEY"],
  hubris: ["HUBRIS_API_KEY"],
  huggingface: ["HF_TOKEN"],
  humain: ["HUMAIN_API_KEY"],
  hyper: ["HYPER_API_KEY"],
  impossibl: ["IMPOSSIBL_API_KEY"],
  inception: ["INCEPTION_API_KEY"],
  inceptron: ["INCEPTRON_API_KEY"],
  inco: ["INCO_API_KEY"],
  infer: ["INFER_API_KEY"],
  inferall: ["INFERALL_API_KEY"],
  inference: ["INFERENCE_API_KEY"],
  "inference-coop": ["INFERENCE_COOP_API_KEY"],
  inferenceapis: ["INFERENCEAPIS_API_KEY"],
  inferris: ["INFERRIS_API_KEY"],
  infersia: ["INFERSIA_API_KEY"],
  inferx: ["INFERX_API_KEY"],
  infomaniak: ["INFOMANIAK_API_KEY", "INFOMANIAK_PRODUCT_ID"],
  "io-net": ["IOINTELLIGENCE_API_KEY"],
  isoquant: ["ISOQUANT_API_KEY"],
  iteracompute: ["ITERACOMPUTE_API_KEY"],
  "jad-ai": ["JAD_API_KEY"],
  jalapeno: ["JALAPENO_API_KEY"],
  jiekou: ["JIEKOU_API_KEY"],
  joingonka: ["JOINGONKA_API_KEY"],
  jzstoken: ["JZSTOKEN_API_KEY"],
  keln: ["KELN_API_KEY"],
  kenari: ["KENARI_API_KEY"],
  kilo: ["KILO_API_KEY"],
  "kimi-code-plan-cn": ["KIMI_API_KEY"],
  "kimi-code-plan-global": ["KIMI_API_KEY"],
  kitani: ["KITANI_API_KEY"],
  klavo: ["KLAVO_API_KEY"],
  klingai: ["KLINGAI_API_KEY"],
  klokintegration: ["KLOKINTEGRATION_API_KEY"],
  korouter: ["KOROUTER_API_KEY"],
  kosmik: ["KOSMIK_API_KEY"],
  "kuae-cloud-coding-plan": ["KUAE_API_KEY"],
  kunavo: ["KUNAVO_API_KEY"],
  liquid: ["LIQUID_API_KEY"],
  lithosai: ["LITHOSAI_API_KEY"],
  llmgateway: ["LLMGATEWAY_API_KEY"],
  "llmgateway-providers": ["LLMGATEWAY_API_KEY"],
  llmtech: ["LLMTECH_API_KEY"],
  llmtr: ["LLMTR_API_KEY"],
  lmstudio: ["LMSTUDIO_API_KEY"],
  logits: ["LOGITS_API_KEY"],
  longcat: ["LONGCAT_API_KEY"],
  lowrouter: ["LOWROUTER_API_KEY"],
  lucidquery: ["LUCIDQUERY_API_KEY"],
  lyceum: ["LYCEUM_API_KEY"],
  lynkr: ["LYNKR_API_KEY"],
  mallard: ["MALLARD_API_KEY"],
  meganova: ["MEGANOVA_API_KEY"],
  melious: ["MELIOUS_API_KEY"],
  meragpt: ["MERAGPT_API_KEY"],
  "merge-gateway": ["MERGE_GATEWAY_API_KEY"],
  meta: ["META_MODEL_API_KEY"],
  minimax: ["MINIMAX_API_KEY"],
  "minimax-cn": ["MINIMAX_API_KEY"],
  "minimax-cn-coding-plan": ["MINIMAX_API_KEY"],
  "minimax-coding-plan": ["MINIMAX_API_KEY"],
  mistral: ["MISTRAL_API_KEY"],
  mixlayer: ["MIXLAYER_API_KEY"],
  moark: ["MOARK_API_KEY"],
  modal: ["MODAL_PROXY_TOKEN"],
  "model-oracle-ai": ["MODEL_ORACLE_API_KEY"],
  modelis: ["MODELIS_API_KEY"],
  modelscope: ["MODELSCOPE_API_KEY"],
  modular: ["MODULAR_API_KEY"],
  moneo: ["MONEO_API_KEY"],
  moonshotai: ["MOONSHOT_API_KEY"],
  "moonshotai-cn": ["MOONSHOT_API_KEY"],
  morph: ["MORPH_API_KEY"],
  munito: ["MUNITO_API_KEY"],
  "munito-eu": ["MUNITO_API_KEY"],
  nan: ["NAN_API_KEY"],
  "nano-gpt": ["NANO_GPT_API_KEY"],
  nearai: ["NEARAI_API_KEY"],
  nebius: ["NEBIUS_API_KEY"],
  neon: ["NEON_AI_GATEWAY_BASE_URL", "NEON_AI_GATEWAY_TOKEN"],
  neosmith: ["NEOSMITH_API_KEY"],
  neuralwatt: ["NEURALWATT_API_KEY"],
  nodecode: ["NODECODE_API_KEY"],
  nokeep: ["NOKEEP_API_KEY"],
  nova: ["NOVA_API_KEY"],
  "novita-ai": ["NOVITA_API_KEY"],
  nvidia: ["NVIDIA_API_KEY"],
  oathbreaker: ["OATHBREAKER_API_KEY"],
  obscurify: ["OBSCURIFY_API_KEY"],
  oci: ["OCI_GENAI_API_KEY"],
  ofox: ["OFOX_API_KEY"],
  "ollama-cloud": ["OLLAMA_API_KEY"],
  openai: ["OPENAI_API_KEY"],
  opencode: ["OPENCODE_API_KEY"],
  "opencode-go": ["OPENCODE_API_KEY"],
  openreason: ["OPENREASON_API_KEY"],
  openrouter: ["OPENROUTER_API_KEY"],
  opper: ["OPPER_API_KEY"],
  orcarouter: ["ORCAROUTER_API_KEY"],
  outerlabs: ["OUTERLABS_API_KEY"],
  ovhcloud: ["OVHCLOUD_API_KEY"],
  paraloncloud: ["PARALONCLOUD_API_KEY"],
  pareto: ["PARETO_API_KEY"],
  pendra: ["PENDRA_API_KEY"],
  perplexity: ["PERPLEXITY_API_KEY"],
  "perplexity-agent": ["PERPLEXITY_API_KEY"],
  phala: ["PHALA_AI_API_KEY"],
  phase: ["PHASE_API_KEY"],
  pioneer: ["PIONEER_API_KEY"],
  poe: ["POE_API_KEY"],
  poolside: ["POOLSIDE_API_KEY"],
  powerspring: ["POWERSPRING_API_KEY"],
  prime: ["PRIME_API_KEY"],
  "privatemode-ai": ["PRIVATEMODE_API_KEY"],
  proxystacks: ["RELAY_API_KEY"],
  "qihang-ai": ["QIHANG_API_KEY"],
  "qiniu-ai": ["QINIU_API_KEY"],
  qvac: ["QVAC_API_KEY"],
  rayline: ["RAYLINE_API_KEY"],
  reflection: ["REFLECTION_API_KEY"],
  refuseless: ["REFUSELESS_API_KEY"],
  "regolo-ai": ["REGOLO_API_KEY"],
  requesty: ["REQUESTY_API_KEY"],
  "routing-run": ["ROUTING_RUN_API_KEY"],
  ruapi: ["RUAPI_API_KEY"],
  runcrate: ["RUNCRATE_API_KEY"],
  runinfra: ["RUNINFRA_GATEWAY_KEY"],
  sagg: ["SAGG_API_KEY"],
  sakana: ["SAKANA_API_KEY"],
  "salad-cloud": ["SALAD_CLOUD_API_KEY"],
  sambanova: ["SAMBANOVA_API_KEY"],
  sandbase: ["SANDBASE_API_KEY"],
  "sap-ai-core": ["AICORE_SERVICE_KEY"],
  sarvam: ["SARVAM_API_KEY"],
  scaleway: ["SCALEWAY_API_KEY"],
  "scnet-token-plan": ["SCNET_API_KEY"],
  "scx-ai": ["SCX_API_KEY"],
  sensenova: ["SENSENOVA_API_KEY"],
  siliconflow: ["SILICONFLOW_API_KEY"],
  "siliconflow-cn": ["SILICONFLOW_CN_API_KEY"],
  "snowflake-cortex": ["SNOWFLAKE_ACCOUNT", "SNOWFLAKE_CORTEX_PAT"],
  sokkan: ["SOKKAN_API_KEY"],
  sparrowcodes: ["SPARROWCODES_API_KEY"],
  stackit: ["STACKIT_API_KEY"],
  standardcompute: ["STANDARDCOMPUTE_API_KEY"],
  steadyrouter: ["STEADYROUTER_API_KEY"],
  stepfun: ["STEPFUN_API_KEY"],
  "stepfun-ai": ["STEPFUN_API_KEY"],
  "stepfun-ai-step-plan": ["STEPFUN_API_KEY"],
  "stepfun-step-plan": ["STEPFUN_API_KEY"],
  "stepping-stone": ["STONEY_API_KEY"],
  subconscious: ["SUBCONSCIOUS_API_KEY"],
  submodel: ["SUBMODEL_INSTAGEN_ACCESS_KEY"],
  "superbot-gg": ["SUPERBOT_API_KEY"],
  synthetic: ["SYNTHETIC_API_KEY"],
  synthorai: ["SYNTHORAI_API_KEY"],
  teamorouter: ["TEAMOROUTER_API_KEY"],
  "teapot-router": ["TEAPOT_ROUTER_API_KEY"],
  "tencent-coding-plan": ["TENCENT_CODING_PLAN_API_KEY"],
  "tencent-token-plan": ["TENCENT_TOKEN_PLAN_API_KEY"],
  "tencent-tokenhub": ["TENCENT_TOKENHUB_API_KEY"],
  tensorx: ["TENSORX_API_KEY"],
  tenstorrent: ["TENSTORRENT_API_KEY"],
  "the-grid-ai": ["THEGRID_API_KEY"],
  therouter: ["THEROUTER_API_KEY"],
  thinkingmachines: ["TINKER_API_KEY"],
  tinfoil: ["TINFOIL_API_KEY"],
  toapis: ["TOAPIS_API_KEY"],
  togetherai: ["TOGETHER_API_KEY"],
  tokengo: ["TOKENGO_API_KEY"],
  tokenify: ["TOKENIFY_API_KEY"],
  tokenlab: ["TOKENLAB_API_KEY"],
  tokenrouter: ["TOKENROUTER_API_KEY"],
  tokenwatt: ["TOKENWATT_API_KEY"],
  trustedrouter: ["TRUSTEDROUTER_API_KEY"],
  trustedtokens: ["TRUSTEDTOKENS_API_KEY"],
  turion: ["TURION_API_TOKEN"],
  typesafe: ["TYPESAFE_API_KEY", "TYPESAFE_AI_API_KEY"],
  "umans-ai": ["UMANS_AI_API_KEY"],
  "umans-ai-coding-plan": ["UMANS_AI_CODING_PLAN_API_KEY"],
  unbiased: ["UNBIASED_API_KEY"],
  uncensuredai: ["UNCENSURED_API_KEY"],
  unorouter: ["UNOROUTER_API_KEY"],
  unrestricted: ["UNRESTRICTED_API_KEY"],
  uplinkswitch: ["UPLINKSWITCH_API_KEY"],
  upstage: ["UPSTAGE_API_KEY"],
  vancine: ["VANCINE_API_KEY"],
  venice: ["VENICE_API_KEY"],
  vercel: ["AI_GATEWAY_API_KEY"],
  verda: ["VERDA_INFERENCE_API_KEY"],
  vispark: ["VISPARK_LAB_API_KEY"],
  vivgrid: ["VIVGRID_API_KEY"],
  volcengine: ["ARK_API_KEY"],
  "volcengine-coding-plan": ["ARK_CODING_PLAN_API_KEY"],
  vultr: ["VULTR_API_KEY"],
  "wafer.ai": ["WAFER_API_KEY"],
  wallaby: ["WALLABY_API_KEY"],
  wally: ["WALLY_API_KEY"],
  wandb: ["WANDB_API_KEY"],
  watsonx: ["WATSONX_AI_APIKEY", "WATSONX_AI_PROJECT_ID"],
  watt: ["WATT_API_KEY"],
  xai: ["XAI_API_KEY"],
  xiaomi: ["XIAOMI_API_KEY"],
  "xiaomi-token-plan-ams": ["XIAOMI_API_KEY"],
  "xiaomi-token-plan-cn": ["XIAOMI_API_KEY"],
  "xiaomi-token-plan-sgp": ["XIAOMI_API_KEY"],
  xpersona: ["XPERSONA_API_KEY"],
  xxapi: ["XXAPI_API_KEY"],
  zai: ["ZHIPU_API_KEY"],
  "zai-coding-plan": ["ZHIPU_API_KEY"],
  zeldoc: ["ZELDOC_API_KEY"],
  zenifra: ["ZENIFRA_AI_API_KEY", "ZENIFRA_AI_KEY"],
  zenmux: ["ZENMUX_API_KEY"],
  zerogpu: ["ZEROGPU_API_KEY"],
  zhipuai: ["ZHIPU_API_KEY"],
  "zhipuai-coding-plan": ["ZHIPU_API_KEY"],
  zro: ["ZRO_API_KEY"],
});

/**
 * The catalog providers whose variables belong to a general-purpose platform
 * account: the forge and the cloud and data platforms. A dispatch that names
 * one is refused (ADR-022 § 17), because the stage would run on a login the
 * operator keeps for other tools, which can be a subscription or OAuth one.
 * A copy of `openCodePlatformProviders` in
 * internal/execution/adapters/opencode_isolation.go.
 */
export const OPENCODE_PLATFORM_PROVIDERS: readonly string[] = Object.freeze([
  "amazon-bedrock",
  "cloudflare-ai-gateway",
  "cloudflare-workers-ai",
  "databricks",
  "digitalocean",
  "github-copilot",
  "gitlab",
  "google-vertex",
  "google-vertex-anthropic",
  "huggingface",
  "snowflake-cortex",
  "vultr",
  "wandb",
]);

/**
 * The OpenCode provider key of a `<provider>/<model>` value: everything before
 * the first slash, the way OpenCode splits `-m`.
 */
export function openCodeProviderKey(model: string): string {
  const slash = model.indexOf("/");
  return slash < 0 ? model : model.slice(0, slash);
}

/** The variables the catalog binds to the provider `model` names, or none. */
export function openCodeProviderEnv(model: string): readonly string[] {
  const key = openCodeProviderKey(model);
  return Object.hasOwn(OPENCODE_CATALOG_ENV, key) ? OPENCODE_CATALOG_ENV[key] : [];
}

/**
 * The inherited NIGHTGAUGE_* variables an opencode child keeps (#1657). The
 * rest of the namespace — operator settings and secrets such as
 * NIGHTGAUGE_LM_STUDIO_API_KEY, NIGHTGAUGE_JIRA_TOKEN or
 * NIGHTGAUGE_AUDIT_API_KEY — never reaches it. The set is exactly what is read
 * or exported for the child, and tests/cli/childEnv.test.ts derives it from
 * those sources, and compares it to the Go OpenCodeNightgaugeEnvAllow in
 * the golden (`nightgauge_env_allow`), failing when they differ. A variable
 * the operator's part of the per-run config references as {env:NAME} is kept
 * too, never one only the repository's `mcp` block references (#4261,
 * {@link openCodeWithholdsNightgaugeEnv}). The sources:
 *   - the Nightgauge OpenCode plugin's reads
 *     (internal/execution/opencodeplugin/plugin/): NIGHTGAUGE_BIN,
 *     NIGHTGAUGE_EDIT_HOOK_DIAGNOSTICS, NIGHTGAUGE_OUTPUT_FILE,
 *     NIGHTGAUGE_RUN_ID (its NIGHTGAUGE_OPENCODE_* handshake variables come
 *     from the run config only);
 *   - the Go opencode adapter's per-spawn contract (BuildCommand in
 *     opencode.go) and the manager's exports (composeStageEnv:
 *     NIGHTGAUGE_BIN, NIGHTGAUGE_SKILL_DIR);
 *   - what the SDK OpenCodeAdapter reads for its stage (NIGHTGAUGE_MODEL,
 *     NIGHTGAUGE_REPO, NIGHTGAUGE_TARGET_REPO).
 */
export const OPENCODE_NIGHTGAUGE_ALLOW: ReadonlySet<string> = new Set([
  "NIGHTGAUGE_ADAPTER",
  "NIGHTGAUGE_BIN",
  "NIGHTGAUGE_CONTEXT_FILE",
  "NIGHTGAUGE_DISPATCH_MODEL",
  "NIGHTGAUGE_EDIT_HOOK_DIAGNOSTICS",
  "NIGHTGAUGE_ISSUE_NUMBER",
  "NIGHTGAUGE_MODEL",
  "NIGHTGAUGE_OUTPUT_FILE",
  "NIGHTGAUGE_OUTPUT_FORMAT",
  "NIGHTGAUGE_REPO",
  "NIGHTGAUGE_RUN_ID",
  "NIGHTGAUGE_SKILL_DIR",
  "NIGHTGAUGE_STAGE",
  "NIGHTGAUGE_TARGET_REPO",
]);

/** A `{env:NAME}` reference in a per-run config (`openCodeConfigEnvRef`). */
const OPENCODE_CONFIG_ENV_REF = /\{env:([^}]*)\}/g;

/** The per-run config's top-level key holding the repository's MCP servers. */
const OPENCODE_CONFIG_MCP_KEY = "mcp";

/**
 * Every NAME a per-run config references as `{env:NAME}` outside its top-level
 * `mcp` block (#4261). The MCP servers come from the repository's default
 * branch, so a reference there must not keep a withheld variable. Content that
 * is not a JSON object yields nothing (fail closed). The twin of
 * `openCodeOperatorEnvRefs` (opencode_config.go).
 */
function openCodeOperatorEnvRefs(configContent: string): Set<string> {
  let top: unknown;
  try {
    top = JSON.parse(configContent);
  } catch {
    return new Set();
  }
  if (top === null || typeof top !== "object" || Array.isArray(top)) return new Set();
  const refs = new Set<string>();
  for (const [key, value] of Object.entries(top as Record<string, unknown>)) {
    if (key === OPENCODE_CONFIG_MCP_KEY) continue;
    for (const m of (JSON.stringify(value) ?? "").matchAll(OPENCODE_CONFIG_ENV_REF)) refs.add(m[1]);
  }
  return refs;
}

/**
 * Whether an inherited NIGHTGAUGE_* variable named `key` is withheld from an
 * opencode child whose per-run config is `configContent` (#1657): every one
 * outside {@link OPENCODE_NIGHTGAUGE_ALLOW}, except one the operator's part of
 * the config references as `{env:KEY}` (an endpoint's api_key_env), which
 * OpenCode resolves in its own environment. A reference in the repository's
 * `mcp` block keeps nothing (#4261). The twin of
 * `OpenCodeWithholdsNightgaugeEnv` (opencode_isolation.go). A name outside the
 * namespace is not decided here.
 */
export function openCodeWithholdsNightgaugeEnv(key: string, configContent: string): boolean {
  if (!key.startsWith("NIGHTGAUGE_") || OPENCODE_NIGHTGAUGE_ALLOW.has(key)) return false;
  return !openCodeOperatorEnvRefs(configContent).has(key);
}

/**
 * The provider base-URL variables an opencode dispatch withholds whatever its
 * provider, a copy of `openCodeEndpointEnv` in
 * internal/execution/adapters/opencode_isolation.go (the drift guard in
 * tests/cli/childEnv.test.ts parses it).
 */
export const OPENCODE_ENDPOINT_ENV: readonly string[] = Object.freeze([
  "ANTHROPIC_BASE_URL",
  "OPENAI_BASE_URL",
]);

/** The prefix of OpenCode's own variables, every one of which is withheld. */
export const OPENCODE_WITHHELD_PREFIX = "OPENCODE_";

const OPENCODE_CATALOG_NAMES: ReadonlySet<string> = new Set(
  Object.values(OPENCODE_CATALOG_ENV).flat()
);
const OPENCODE_PLATFORM_NAMES: ReadonlySet<string> = new Set(
  OPENCODE_PLATFORM_PROVIDERS.flatMap((p) => OPENCODE_CATALOG_ENV[p] ?? [])
);

/**
 * Whether an inherited variable named `key` is withheld from an opencode
 * dispatch to `model`: the TS twin of `OpenCodeWithholdsEnv`
 * (opencode_isolation.go). Every `OPENCODE_*` variable, the provider base
 * URLs, and every catalog variable of a model service other than the
 * dispatched one; a platform provider's variables (the forge token, the cloud
 * credentials) never. Decided on the name alone.
 */
export function openCodeWithholdsEnv(model: string, key: string): boolean {
  if (key.startsWith(OPENCODE_WITHHELD_PREFIX) || OPENCODE_ENDPOINT_ENV.includes(key)) return true;
  if (!OPENCODE_CATALOG_NAMES.has(key) || OPENCODE_PLATFORM_NAMES.has(key)) return false;
  return !openCodeProviderEnv(model.trim()).includes(key);
}

/**
 * The withheld set of an opencode dispatch to `model` whose per-run config is
 * `configContent`, as data: the TS twin of `OpenCodeEnvWithholdFor`
 * (opencode_config.go), the `env_withhold` that `nightgauge opencode config`
 * prints. An inherited variable is withheld when it is one of `names`, or
 * when it starts with one of `prefixes` and is not one of `keep`
 * ({@link openCodeEnvWithholdHas}). Names and keep are sorted and unique.
 */
export function openCodeEnvWithholdFor(
  model: string,
  configContent = ""
): { prefixes: string[]; names: string[]; keep: string[] } {
  const names = new Set<string>(OPENCODE_ENDPOINT_ENV);
  for (const name of OPENCODE_CATALOG_NAMES) {
    if (openCodeWithholdsEnv(model, name)) names.add(name);
  }
  const keep = new Set<string>(OPENCODE_NIGHTGAUGE_ALLOW);
  for (const name of openCodeOperatorEnvRefs(configContent)) {
    if (name.startsWith("NIGHTGAUGE_")) keep.add(name);
  }
  return {
    prefixes: [OPENCODE_WITHHELD_PREFIX, "NIGHTGAUGE_"],
    names: [...names].sort(),
    keep: [...keep].sort(),
  };
}

/** Whether a withheld set (`env_withhold`) withholds an inherited variable named `name`. */
export function openCodeEnvWithholdHas(
  withhold: { prefixes: readonly string[]; names: readonly string[]; keep?: readonly string[] },
  name: string
): boolean {
  if (withhold.names.includes(name)) return true;
  if (!withhold.prefixes.some((p) => name.startsWith(p))) return false;
  return !(withhold.keep ?? []).includes(name);
}
