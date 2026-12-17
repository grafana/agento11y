# Changelog

## [0.60.1] - 2026-12-17

### Bug Fixes

- **plugins/agento11y**: import Claude Code skill loads (#1349)

## [0.60.0] - 2026-12-17

### Features

- **plugins/agento11y**: add local guard replay (#1344)
- **plugins/agento11y**: count local Branches rows by the branches sessions pushed (#1341)

## [0.59.0] - 2026-12-16

### Breaking Changes

- **plugins/agento11y**: rename Cursor to Grok Build (#1242)
- **plugins**: keep the working directory out of metadata_only exports (#1203)

### Features

- **plugins/agento11y**: open search results at matching turn (#1339)
- **plugins/agento11y**: show session cost by token type and turn (#1340)
- **plugins/agento11y**: open sessions from analytics branch rows (#1323)
- **plugins/agento11y**: page sessions in local viewer (#1329)
- **plugins/agento11y**: add local search and local show CLI commands (#1287)
- **plugins/agento11y**: tag Codex and Grok Build generations with the branches they pushed (#1325)
- **plugins/agento11y**: export local sessions as Markdown (#1322)
- **plugins/agento11y**: mark recently active sessions in local viewer (#1319)
- **plugins/agento11y**: tag Claude Code generations with the branches they pushed (#1283)
- **plugins/agento11y**: add GitHub repo link to local viewer header (#1286)
- **plugins/agento11y**: import every agent's history by default in the CLI (#1251)
- **plugins/agento11y**: import every agent's history at once in the local app (#1250)
- **plugins/agento11y**: add login --protocol to save the generation transport (#1240)
- **plugins/agento11y**: copy resume commands from local viewer (#1034)
- **plugins/agento11y**: default generation export to OTel (#1013)
- **plugins/agento11y**: add localreceiver package for hosting the receiver in-process (#1237)
- **plugins/agento11y**: make receiver lifecycle safe for hosts (#1235)
- **plugins/agento11y**: add local guard activity (#1233)
- **plugins/agento11y**: capture Antigravity desktop sessions (#1221)
- **providers**: map OpenAI cache-write tokens in all five SDKs (#1231)
- **plugins/agento11y**: support Google Antigravity CLI capture, history and guards (#1176)
- **plugins/agento11y**: rename the local app's header to agento11y (#1173)

### Bug Fixes

- **plugins/agento11y**: keep metric keys and parent IDs across backlog chunks (#1337)
- **plugins/agento11y**: export a Claude Code backlog in chunks (#1335)
- **plugins/agento11y**: apply Sessions filters to token chart (#1320)
- **plugins/agento11y**: attach Grok Build tool calls to their turn (#1246)
- **plugins/agento11y**: attribute headless Grok Build sessions to the signed-in account (#1280)
- **plugins/agento11y**: restore first-run setup and the unconfigured doctor warning under OTel (#1241)
- **plugins/agento11y**: export Claude Code and Cursor thinking text (#1234)
- **deps**: update Renovate dependency and security PRs (#1183)

## [0.58.0] - 2026-11-26

### Features

- **claude-code**: report slash-invoked skills like Skill tool loads (#1124)

### Bug Fixes

- **ci**: remove orphaned codex child processes in flaky test (#1120)
- **plugins/agento11y**: keep Codex turn usage past an oversized line (#1027)

## [0.57.0] - 2026-11-04

### Features

- **plugins/agento11y**: add agent filter to the local viewer's Analytics page (#713)

### Bug Fixes

- **plugins**: preserve usage opt-outs in child processes (#1016)

## [0.56.0] - 2026-11-02

### Breaking Changes

- **plugins**: drop OS username fallback for user auto tag (#940)

### Features

- **plugins/agento11y**: forward local telemetry to multiple destinations (#1008)
- **plugins/pi**: expand guards, fix telemetry, and report export failures (#1000)

### Bug Fixes

- **plugins/agento11y**: keep a reopened Cursor chat's session metadata (#1001)
- **plugins/agento11y**: count a retried turn's metrics once (#1002)

## [0.55.0] - 2026-10-30

### Features

- **plugins/agento11y**: export the coding agent guard packs for Cloud (#945)

### Bug Fixes

- **plugins/agento11y**: stop history imports recording live metrics (#997)

## [0.54.0] - 2026-10-29

### Features

- **sdk**: add skill identity to tool execution metrics (#979)

### Bug Fixes

- **plugins/agento11y**: pin SDK to merged main commit (#986)

## [0.53.0] - 2026-10-28

### Features

- **plugins/agento11y**: report skill loads from Copilot and Vibe (#973)
- **plugins/agento11y**: add local skill analytics (#963)

### Bug Fixes

- **plugins/agento11y**: decode local OTLP JSON trace IDs (#974)
- **plugins/agento11y**: move Claude Code installs off the legacy marketplace (#969)
- **security/high/plugins/agento11y**: update dependency happy-dom to v21 [security] (#937)
- **security/unknown/plugins/agento11y**: update module golang.org/x/net to v0.62.0 [security] (#960)
- **plugins/agento11y**: mark Codex usage as input-inclusive (#949)

## [0.52.0] - 2026-10-26

### Features

- trace tool context and skill loads across agents (#925)
- **plugins/agento11y**: add experimental OTel generation export (#921)
- **sdk**: trace skill loads, resource reads, and commands (#920)
- **plugins/agento11y**: resolve coding agent identity locally (#916)
- **plugins/agento11y**: support opencode v2 history (#890)
- **plugins/opencode**: support opencode v2 (#876)

### Bug Fixes

- **plugins/agento11y**: preserve Codex metadata and deep Git roots (#917)
- **plugins/agento11y**: export Claude Code subagent transcript usage (#918)
- **plugins/agento11y**: Codex tenant-only export auth and live conversation titles (#893)
- **agento11y**: omit usage stats from development builds (#889)
- **lint**: check the errors golangci-lint v2.15.0 now flags (#885)

## [0.51.0] - 2026-10-16

### Features

- **plugins**: wire anonymous CLI usage statistics (#877)

## [0.50.0] - 2026-10-15

### Features

- **plugins/agento11y**: support Windows launcher and local mode (#634)
- **python**: add Harbor live publishing and job import (#870)

### Bug Fixes

- **plugins/agento11y**: recognize more spellings of the local daemon (#875)
- **plugins/pi**: preserve reasoning token counts (#872)

### Documentation

- **plugins**: document CLI usage statistics and the opt-out (#864)

## [0.49.0] - 2026-10-13

### Features

- **plugins**: add CLI usage statistics library (#859)
- **plugins**: add experimental Kiro CLI capture (#817)
- **plugins**: import history across coding agents (#782)
- **plugins**: require healthy Cloud export in doctor (#783)
- **local**: add last 30 days time range (#785)
- **plugins/agento11y**: move local guards to Security tab (#778)
- **guards**: add local readiness controls (#777)

### Bug Fixes

- **plugins/agento11y**: only a local import answers the viewer's offer (#866)
- **local**: wrap the history import banner and name the Cloud import (#857)
- **plugins/agento11y**: keep a history import ledger per destination (#860)
- **security**: resolve medium+ CVEs in Go and Python dependencies (#862)
- **plugins/agento11y**: redact imported titles before cutting them (#856)
- **plugins/agento11y**: give every imported Cursor turn the session's title (#834)
- **plugins/agento11y**: title Claude Code sessions with Claude Code's own titles (#832)
- **plugins/agento11y**: title Claude Code sessions from the typed prompt (#830)
- **local**: price Cursor Grok slugs without the cursor- prefix (#818)
- **local**: stop chart clicks from drawing a stretched focus oval (#800)
- **local**: keep chart hover tooltips above KPI tiles (#798)

## [0.48.0] - 2026-09-17

### Bug Fixes

- **plugins/agento11y**: bound tool payloads on export in the Codex, Cursor, and Claude Code mappers (#750)
- **plugins/agento11y**: on Stop, wait for Claude Code's closing turn to land (#769)
- **plugins/agento11y**: don't wait out the settle window on Claude Code metadata lines (#770)

### Documentation

- document mise Aqua installation for agento11y (#772)
- add local guard setup guide and skill (#767)

## [0.47.0] - 2026-09-16

### Features

- **plugins/agento11y**: add local guards test command (#760)
- **plugins/agento11y**: improve CLI help views (#761)

### Bug Fixes

- **security/unknown/plugins/agento11y**: update module google.golang.org/grpc to v1.83.2 [security] (#733)
- **security/medium/plugins/agento11y**: update dependency vitest to v4.1.11 [security] (#734)
- **guards**: preserve local enforcement and saved rule state (#759)

## [0.46.0] - 2026-09-15

### Features

- **local**: add Branches and MCP tools cards to analytics overview (#748)
- **plugins/agento11y**: set the built-in entrypoint tag on Cursor generations (#753)

## [0.45.0] - 2026-09-15

### Features

- **plugins/agento11y**: evaluate local guard rules in the daemon (#643)
- **plugins/agento11y**: honor AGENTO11Y_AGENT_VERSION in Claude Code and Cursor (#751)

### Bug Fixes

- **plugins/agento11y**: let local stop outlast the daemon's drain (#754)

## [0.44.0] - 2026-09-14

### Features

- **plugins**: add claude plugin eval export support (#743)

### Bug Fixes

- **local**: avoid repeating historical user prompts (#742)
- **plugins/agento11y**: keep reading transcripts past an oversized line (#711)
- **plugins/agento11y**: accept a pasted full export URL as the endpoint (#714)
- **security**: resolve 75 CVEs across the npm, Python and Go dependency trees (#718)
- **security/high/plugins/agento11y**: update module google.golang.org/grpc to v1.83.1 [security] (#703)

## [0.43.0] - 2026-08-27

### Features

- **plugins**: send conversation IDs in guard requests (#694)

### Bug Fixes

- **plugins/agento11y**: show token counts above 1B in the local viewer (#686)

## [0.42.0] - 2026-08-27

### Bug Fixes

- **plugins/agento11y**: fix local viewer analytics tab numbers calculation (#689)

## [0.41.0] - 2026-08-26

### Bug Fixes

- **plugins/agento11y**: fix local viewer session stats row (#685)
- **plugins/agento11y**: write only agento11y config keys from local UI (#684)

## [0.40.0] - 2026-08-26

### Features

- **plugins/agento11y**: support changing theme with c-t (#682)

## [0.39.0] - 2026-08-26

### Features

- **plugins/agento11y**: add local viewer light theme (#671)

## [0.38.0] - 2026-08-25

### Features

- **plugins/agento11y**: add tools analytics to local viewer (#663)

## [0.37.0] - 2026-08-24

### Features

- **plugins/agento11y**: add local daemon setting to the login command (#660)
- **plugins/agento11y**: add history import date picker (#656)
- **plugins/agento11y**: add opencode history import (#657)
- **plugins/agento11y**: add local viewer analytics tab (#650)
- **plugins/agento11y**: add guard settings to local viewer (#646)
- **plugins/agento11y**: block denied prompts (#647)
- **plugins/agento11y**: change coding agent tags selector (#645)
- **plugins/agento11y**: split local viewer into separate files (#644)

### Bug Fixes

- **plugins/agento11y**: enable coding agent tags by default (#649)

### Documentation

- add agento11y gif (#655)

## [0.36.0] - 2026-08-20

### Features

- **plugins/agento11y**: show that forwarding is disabled in local mode (#640)
- **plugins**: support AGENTO11Y_LOCAL env var in Pi and OpenCode (#635)

### Documentation

- **plugins/agento11y**: fix README demo video playback (#632)
- **plugins/agento11y**: add coding agent observability demo video (#630)

## [0.35.0] - 2026-08-20

### Features

- **plugins/agento11y**: add agento11y local open command (#624)

### Bug Fixes

- **plugins/agento11y**: align local viewer settings layout (#627)
- **plugins/agento11y**: honor local mode in history import (#625)

### Documentation

- **plugins/agento11y**: collocate fleet reconcile with noninteractive install (#629)
- clarify coding-agent vs SDK paths in READMEs (#622)

## [0.34.0] - 2026-08-20

### Features

- **plugins/agento11y**: report Claude Code input tokens including cache (#599)
- **plugins/agento11y**: support new mistral vibe hooks (#601)
- **plugins/agento11y**: register additional managed installers (#611)
- **plugins/agento11y**: reconcile managed agent installs (#610)

### Bug Fixes

- **plugins/agento11y**: send gemini as the provider for Gemini models (#600)

## [0.33.0] - 2026-08-19

### Features

- **plugins/agento11y**: enable auto_coding_agent_tags by default in local mode (#617)

## [0.32.0] - 2026-08-19

### Features

- **plugins/agento11y**: ask for local or cloud mode on first run (#614)
- **plugins/agento11y**: add noninteractive agent installs (#608)

### Bug Fixes

- **plugins/agento11y**: price Cursor Grok turns against the xAI catalog (#613)
- **plugins/agento11y**: import pi session workspace tags (#612)
- **plugins/agento11y**: fix Cursor unknown model generations (#609)
- **plugins/agento11y**: import Cursor agent-transcript JSONL history (#594)

## [0.31.0] - 2026-08-18

### Features

- **plugins/agento11y**: add local viewer filtering and grouping (#597)

### Documentation

- update coding agents o11y documentation (#598)

## [0.30.0] - 2026-08-18

### Features

- **plugins/agento11y**: show commit hash for dev versions (#593)
- **plugins/agento11y**: add CSP to local viewer (#595)
- **plugins/agento11y**: require JSON media types for local writes (#591)
- **plugins/agento11y**: route hook captures to local mode (#588)
- **plugins/agento11y**: refresh local viewer design (#589)
- **plugins/agento11y**: add noninteractive managed install (#570)

### Bug Fixes

- **plugins/agento11y**: fix Cursor conversation titles (#590)

## [0.29.0] - 2026-08-17

### Features

- **plugins/agento11y**: update login form in the local viewer (#581)

## [0.28.0] - 2026-08-17

### Breaking Changes

- bump default timeout to 30s and support overriding via env var (#566)

### Features

- **plugins/agento11y**: redesign local conversation viewer (#569)
- **plugins/agento11y**: import Cursor chat history (#568)
- **plugins/agento11y**: bundle a setup skill in the binary (#546)
- **plugins**: honour AGENTO11Y_REDACT_INPUT_MESSAGES in every coding agent plugin (#563)

### Bug Fixes

- **plugins/agento11y**: add prompt redaction row to test expectation (#567)

## [0.27.0] - 2026-08-11

### Features

- **plugins/agento11y**: accept credentials block in login (#554)

## [0.26.0] - 2026-08-10

### Features

- **plugins/agento11y**: export agent reported cost as cost_usd everywhere (#550)

### Bug Fixes

- **plugins/agento11y**: stamp local conversation files with their last activity (#556)

### Performance

- **plugins/agento11y**: cache per-file summaries for the local viewer (#555)

## [0.25.0] - 2026-08-06

### Features

- **plugins**: add opt-in AGENTO11Y_AUTO_TAGS for user, repo, and branch (#543)
- **plugins/agento11y**: honour AGENTO11Y_AGENT_NAME in coding agent plugins (#544)
- **redaction**: generate secret patterns from one table and pin cross-SDK parity (#539)
- **plugins/agento11y**: import pi session history (#535)

## [0.24.0] - 2026-08-04

### Features

- **plugins/agento11y**: check credentials and accept flags in login (#530)
- **plugins/agento11y**: import Claude Code and Codex session history (#531)

### Bug Fixes

- **plugins/agento11y**: improve doctor endpoint checks (#520)
- **plugins/agento11y**: separate 401 and 403 in doctor --probe (#508)
- **plugins/agento11y**: give Claude Code spans real time windows (#519)

### Performance

- **plugins/agento11y**: stop decoding all files on each local viewer request (#521)

### Documentation

- add Vibe to agent list and fix auto-update docs (#507)

## [0.23.0] - 2026-08-03

### Features

- **plugins/agento11y**: add a vibe probe to doctor (#500)
- **plugins/agento11y**: redact secrets in Cursor content (#501)
- **plugins/agento11y**: enable local mode with AGENTO11Y_LOCAL env var (#499)
- **plugins/agento11y**: support Cloud guards in --local mode (#487)
- **plugins/agento11y**: opt-in Cloud forwarding for local sessions (#484)

### Bug Fixes

- **security/unknown/plugins/agento11y**: update module go.opentelemetry.io/otel to v1.44.0 [security] (#464)
- **plugins/agento11y**: correct doctor version, alignment, and agent install state (#505)

## [0.22.0] - 2026-07-28

### Features

- **plugins**: local viewer UI improvements (#475)

## [0.21.0] - 2026-07-28

### Features

- **plugins**: migrate legacy sigil plugin installs to agento11y (#447)

### Bug Fixes

- **security/high/plugins/agento11y**: update module google.golang.org/grpc to v1.82.1 [security] (#442)

### Documentation

- AI Observability -> Agent Observability rename (#450)
- sigil -> agento11y rename in docs, examples and errors (#415)

## [0.20.0] - 2026-07-21

### Breaking Changes

- rename public SDK APIs from sigil to agento11y (#403)

### Features

- **plugins**: rename launcher state folder to agento11y (#404)
- **plugins**: move CLI config to ~/.config/agento11y/config.env (#401)
- **sdk**: rename attributes from sigil.* to agento11y.* (#392)
- rename package identities from sigil-sdk to agento11y (#397)

## [0.19.0] - 2026-07-17

### Features

- **plugins/sigil**: rename sigil CLI to agento11y (#393)
- add AGENTO11Y_* env var aliases with SIGIL_* fallback (#395)

## [0.18.0] - 2026-07-13

_No user-facing changes._

## [0.17.0] - 2026-06-23

### Features

- **plugins/sigil**: add Settings tab to the local viewer (#345)

### Bug Fixes

- **plugins/sigil**: stop local daemons started with go run (#344)

## [0.16.0] - 2026-06-19

### Features

- **plugins/sigil**: prompt for content capture, tags, and guards in login (#335)

## [0.15.0] - 2026-06-18

### Features

- **plugins/cursor**: add tool-call guards (block + transform) (#306)

### Bug Fixes

- **plugins/sigil**: scope the headline model count to the time window (#333)

## [0.14.0] - 2026-06-18

### Features

- **plugins/sigil**: add doctor diagnostic command (#330)
- **plugins/sigil**: add sigil cursor install command (#326)
- **plugins/sigil**: improve design of the local conversation detail view (#331)
- **plugins/sigil**: add stats cards to the conversations list view (#327)
- **plugins/mistral-vibe**: add mistral vibe support (#329)
- **plugins**: add git.branch and cwd built-in tags to pi, opencode, codex, copilot (#328)
- **plugins/copilot**: apply transform/redact guards (#311)
- **plugins**: log when a guard redaction transform is applied (#322)
- **plugins/sigil**: chart token usage in the local viewer (#303)

## [0.13.0] - 2026-06-16

### Features

- **plugins/codex**: apply transform/redact guards (#305)
- **plugins/sigil**: add install script for prebuilt binaries (#298)

## [0.12.0] - 2026-06-12

### Features

- **plugins/claude**: apply transform/redact guards (#297)

## [0.11.0] - 2026-06-06

### Bug Fixes

- **plugins/sigil**: fix compilation on Windows (#291)

### Documentation

- **plugins**: add go install path for Linux and Windows (#289)

## [0.10.0] - 2026-06-05

### Bug Fixes

- **plugins/claude**: capture final assistant turn lost to transcript flush race (#287)

## [0.9.0] - 2026-06-04

### Features

- **plugins/sigil**: add --tag flag to set SIGIL_TAGS on launchers (#285)
- **experiments**: go SDK support for experiments API (#277)
- **plugins/copilot**: VS Code support, surface tracking, guard deny fix (#280)

## [0.8.0] - 2026-06-01

### Features

- **plugins**: send plugin User-Agent on generation export (#273)
- **plugins/sigil**: surface conversation title for Cursor sessions (#223)
- **plugins/sigil**: use first prompt as conversation title for Claude Code (#228)
- **plugins**: wrap guard deny messages with source, tool, and behavior hint (#260)

### Bug Fixes

- **security/unknown**: update module golang.org/x/net to v0.55.0 [security] (#237)

### Documentation

- clarify content capture modes across SDKs and plugins (#229)

## [0.7.0] - 2026-05-27

### Features

- **plugins/sigil**: add opencode launcher (#224)
- **plugins**: auto-update sigil plugins (#185)
- **plugins/codex**: support tool call guards (#213)
- **plugins/copilot**: support tool call guards (#214)

### Bug Fixes

- **plugins/sigil**: set service.instance.id per agent session (#218)

### Documentation

- **plugins**: lead with sigil launcher, hide manual install (#210)

## [0.6.0] - 2026-05-26

### Features

- **plugins/sigil**: add local capture mode (#186)

### Bug Fixes

- pin transitive dependencies (#208)
- **plugins/claude**: advance offset only after assistant response (#187)

## [0.5.0] - 2026-05-21

### Features

- **plugins/copilot**: add sigil copilot launcher (#181)
- **plugins/claude**: support SIGIL_GUARDS_* env vars in Claude Code plugin (#178)
- **plugins/copilot**: move copilot plugin into sigil single binary (#176)
- **plugins/codex**: add sigil codex command (#177)

## [0.4.0] - 2026-05-20

### Features

- **plugins/claude**: preserve Claude Code offsets on empty batches (#175)
- **plugins**: add interactive login flow for sigil (#172)
- **plugins**: add copilot plugin (#164)

### Bug Fixes

- **sdk/go**: surface async export failures through Flush() (#171)

### Documentation

- **plugins**: switch install instructions to brew and simplify (#174)

## [0.3.0] - 2026-05-20

### Features

- **plugins/sigil**: add `sigil claude` launcher with plugin bootstrap (#167)
- **plugins/sigil**: add pi launcher subcommand (#166)

## [0.2.0] - 2026-05-19

### Features

- **plugins**: consolidate claude-code, codex, cursor plugin helpers into single binary (#163)
