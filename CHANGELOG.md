# Changelog

## [0.1.47](https://github.com/pksorensen/vibecast/compare/v0.1.46...v0.1.47) (2026-12-31)


### Features

* vibecast acp can run codex ([b335b12](https://github.com/pksorensen/vibecast/commit/b335b12f922e78d78d5771d7e9fd49bb153cd594))

## [0.1.46](https://github.com/pksorensen/vibecast/compare/v0.1.45...v0.1.46) (2026-12-31)


### Features

* tell the server what the agent does as ACP session updates ([1b493f6](https://github.com/pksorensen/vibecast/commit/1b493f61929522de73b5954d2fdbf228a736ced5))

## [0.1.45](https://github.com/pksorensen/vibecast/compare/v0.1.44...v0.1.45) (2026-12-31)


### Features

* **acp:** speak the Agent Client Protocol upwards with `vibecast acp` ([0f69bbc](https://github.com/pksorensen/vibecast/commit/0f69bbc2a9d9b715e0e026626d93d5d691de0568))

## [0.1.44](https://github.com/pksorensen/vibecast/compare/v0.1.43...v0.1.44) (2026-12-28)


### Bug Fixes

* **stream:** the next job can always go on with the conversation ([288f0d9](https://github.com/pksorensen/vibecast/commit/288f0d94cc3aed65de873862fdf96a2c1aeaf23e))

## [0.1.43](https://github.com/pksorensen/vibecast/compare/v0.1.42...v0.1.43) (2026-12-28)


### Features

* **agents:** a job can end with the agent's turn, and continue in the same conversation ([4bfefb4](https://github.com/pksorensen/vibecast/commit/4bfefb4e4c0959cd77d457f61740957600e03a25))

## [0.1.42](https://github.com/pksorensen/vibecast/compare/v0.1.41...v0.1.42) (2026-12-27)


### Features

* **thread:** list the models and efforts an agent can use ([ba170c5](https://github.com/pksorensen/vibecast/commit/ba170c5f0e9c146f5a5f481b37a29336e37f3cc4))

## [0.1.41](https://github.com/pksorensen/vibecast/compare/v0.1.40...v0.1.41) (2026-12-27)


### Bug Fixes

* **auth:** send the saved login with every call about a session ([8af8156](https://github.com/pksorensen/vibecast/commit/8af8156b4a2b15754ba8b432a86749b7a2b86b82))

## [0.1.40](https://github.com/pksorensen/vibecast/compare/v0.1.39...v0.1.40) (2026-12-26)


### Features

* **agent:** a session interface for threads, with claude and a fake agent ([96f229f](https://github.com/pksorensen/vibecast/commit/96f229f2f661305ed29e282161ce440469305a6b))
* **thread:** the worker behind long-lived threads ([bc4caae](https://github.com/pksorensen/vibecast/commit/bc4caae797358c192e9ad8834c650311ef248597))


### Bug Fixes

* **thread:** a running worker takes no input while the policy file says remote is off ([54dcf1b](https://github.com/pksorensen/vibecast/commit/54dcf1b4a66a6057b0cb1036daa308a918b27da5))
* **thread:** check every id from the platform before it is typed or names a file ([137a08d](https://github.com/pksorensen/vibecast/commit/137a08d9cb3b999fc2390593a61fdd58a0370b84))
* **thread:** keep an agent that is slow to appear, and make sure a given-up one never starts ([5c167a6](https://github.com/pksorensen/vibecast/commit/5c167a6b37b017a7ffe6d95e602ae6852f8f0ae0))
* **thread:** say that an agent did not answer in time, not "signal: killed" ([5118e89](https://github.com/pksorensen/vibecast/commit/5118e89c01652d3b0c19a7ebd672cb207102d848))

## [0.1.39](https://github.com/pksorensen/vibecast/compare/v0.1.38...v0.1.39) (2026-11-25)


### Features

* **broadcast:** end the session when the board asks for a kill ([90fa684](https://github.com/pksorensen/vibecast/commit/90fa6849971133b1e039268eb9ef667f9ea7d11a))


### Bug Fixes

* **broadcast:** read the OAuth URL from the hyperlink target, not the pane text ([3cdf9b2](https://github.com/pksorensen/vibecast/commit/3cdf9b2657dc8cdfceba9d767b26bbba4ebbb2a6))

## [0.1.38](https://github.com/pksorensen/vibecast/compare/v0.1.37...v0.1.38) (2026-11-20)


### Features

* headless operation for an embedded ALP server ([a2dd162](https://github.com/pksorensen/vibecast/commit/a2dd162ded045307ebaf3abe8d277d0bbdbdf664))
* headless operation for an embedded ALP server ([1292f2e](https://github.com/pksorensen/vibecast/commit/1292f2e4c6702da09f150067a1f5ccca44005611))


### Bug Fixes

* **codex:** forward AGENTICS_AUTO_GIT and the commit-back variables into the vibecast MCP server by name, so stop_broadcast's uncommitted-changes refusal and push work under codex ([1292f2e](https://github.com/pksorensen/vibecast/commit/1292f2e4c6702da09f150067a1f5ccca44005611))
* **hooks:** make the auto-git Stop block actually block, with a budget ([a45fdcb](https://github.com/pksorensen/vibecast/commit/a45fdcb040a5d665cdab80e51818e29fd25640e3))

## [0.1.37](https://github.com/pksorensen/vibecast/compare/v0.1.36...v0.1.37) (2026-09-18)


### Bug Fixes

* **auto-git:** propagate commit-back credentials through tmux ([cfdcf90](https://github.com/pksorensen/vibecast/commit/cfdcf906c71d07540ae6064f7ebc6b8eedab24c1))
* propagate model provider env into tmux ([26fddfc](https://github.com/pksorensen/vibecast/commit/26fddfc03db28476d7f4900a16b5e4d1fd9a7d69))

## [0.1.36](https://github.com/pksorensen/vibecast/compare/v0.1.35...v0.1.36) (2026-09-04)


### Bug Fixes

* **broadcast:** vælg menupunktet ved navn i stedet for at gætte på defaulten ([f1319f4](https://github.com/pksorensen/vibecast/commit/f1319f4f2f34bfec6e524b9ccfd247fa8a3be72d))

## [0.1.35](https://github.com/pksorensen/vibecast/compare/v0.1.34...v0.1.35) (2026-09-03)


### Features

* **mcp:** send_notification — nå mennesket når kørslen venter på det ([eb8b833](https://github.com/pksorensen/vibecast/commit/eb8b83380bf5eb7841a004ab8ad95c9a89052e27))

## [0.1.34](https://github.com/pksorensen/vibecast/compare/v0.1.33...v0.1.34) (2026-08-28)


### Bug Fixes

* **hooks:** only park when the server confirms it is holding the session ([0c5e237](https://github.com/pksorensen/vibecast/commit/0c5e237eded662f13de5c0315c1ed298aa08e5d4))

## [0.1.33](https://github.com/pksorensen/vibecast/compare/v0.1.32...v0.1.33) (2026-08-28)


### Features

* **hooks:** let a parked agent wait instead of forcing it to continue ([48f2a49](https://github.com/pksorensen/vibecast/commit/48f2a495ccb9ba979bf60e862ab1ee971c95b025))

## [0.1.32](https://github.com/pksorensen/vibecast/compare/v0.1.31...v0.1.32) (2026-08-17)


### Bug Fixes

* **agentics:** authenticate runner live streams ([31bb401](https://github.com/pksorensen/vibecast/commit/31bb4016d7c0034b4eec75f47b2c114273553349))
* **auto-git:** preserve external repository credentials ([7c36029](https://github.com/pksorensen/vibecast/commit/7c3602995bce1590ff9b45a46ae8fc17df733d19))
* **broadcast:** re-run the job prompt after an onboarding login ([98c0b04](https://github.com/pksorensen/vibecast/commit/98c0b04148f88ea68f5be11dff72ee4e9e5d6aac))
* **broadcast:** type /login when the pane reports "Not logged in" ([6407ef0](https://github.com/pksorensen/vibecast/commit/6407ef04be994e01ed469ae3d681b195f110beec))

## [0.1.31](https://github.com/pksorensen/vibecast/compare/v0.1.30...v0.1.31) (2026-07-15)


### Features

* **agent:** codex adapter increment 1 — launch surface + config seed (C01 green) ([62b73ca](https://github.com/pksorensen/vibecast/commit/62b73ca348d266808174a8e9f9487fa5e199d4da))
* **agent:** extract internal/agent adapter seam — byte-identical Claude launch ([4184b41](https://github.com/pksorensen/vibecast/commit/4184b4185cbebcd49d159905a3dca682bd147ff2))
* **agent:** production config-seed seam; codex self-provisions CODEX_HOME ([c03304a](https://github.com/pksorensen/vibecast/commit/c03304aee7f8ed69453ad5bce7198c75926cb54c))
* **codex:** C02 session identity via discover-identity write-back ([171bd24](https://github.com/pksorensen/vibecast/commit/171bd24fe2851cf42716956f6960b5b731ff629a))
* **codex:** C05 green — run codex with -s danger-full-access (guard-hook floor) ([8c24ac6](https://github.com/pksorensen/vibecast/commit/8c24ac6ea63575599bc956636ef78cf1028179ab))
* **codex:** C07 green — job-mode developer_instructions mandate drives stop_broadcast ([2cb3eb0](https://github.com/pksorensen/vibecast/commit/2cb3eb074fa2a0498433907f9d7f9e4307b346b2))
* **conformance:** C09 resume-relaunch green — Runner VIBECAST_RESUME_SESSION_ID contract ([39c7fa4](https://github.com/pksorensen/vibecast/commit/39c7fa4f1ebec0272ff8bf4ec2d803a487ce6629))
* **conformance:** codex C08/C09/C11 green — guard deny, resume, typed-prompt seams ([3d6b216](https://github.com/pksorensen/vibecast/commit/3d6b21666a1177b0d84164229d8652414c89d94a))
* **hooks:** record guard denies to per-stream ledger + C08 conformance scenario ([a36f27d](https://github.com/pksorensen/vibecast/commit/a36f27def2dfd2239926a8a14bdc6b730ed0c00e))
* **pi:** C03/C04/C06 green — Foundry model wiring + filter-safe prompts + Stop fallbacks ([3b801bd](https://github.com/pksorensen/vibecast/commit/3b801bdbbb0b8f3d0882fc016a5a07b53d6b7e68))
* **pi:** C05/C07/C08/C09/C11 green — pi adapter is 11/11 conformance-complete ([92342d2](https://github.com/pksorensen/vibecast/commit/92342d245af548bcf19e0081b3432f34e1e7e08b))
* **pi:** hook-bridge extension + config-seed — C01 green ([72f5948](https://github.com/pksorensen/vibecast/commit/72f594882323d31835782204dc037f2f1f8dd92c))
* **pi:** pi adapter launch/resume command builder + golden tests ([826a89d](https://github.com/pksorensen/vibecast/commit/826a89d5e7f6bb7e521b9351e4beaa14b911d68e))
* **vibecast:** codex C04 — station system-prompt append + rollout→claude transcript normalization ([ce03f45](https://github.com/pksorensen/vibecast/commit/ce03f4576f3f5a3ac8aa86648323198947d41d63))


### Bug Fixes

* **agent:** seed agent config on interactive --resume respawn too ([fc8d742](https://github.com/pksorensen/vibecast/commit/fc8d742a3f3b4cae76e30831d1c2fc6898bea55d))
* **codex:** disable plugins feature — deterministic launch, no marketplace clone ([ac9fd3c](https://github.com/pksorensen/vibecast/commit/ac9fd3cb35f55195666fb9bbbd62286799fea5c0))
* **hooks:** wait for late transcript flush so turn-end reply isn't dropped ([6883668](https://github.com/pksorensen/vibecast/commit/6883668f86fe27be9b4e7b1e1e291441fcf01bfe))
* **vibecast:** make graceful stop idempotent so session-event `end` is never dropped ([5aa5ec1](https://github.com/pksorensen/vibecast/commit/5aa5ec16f2be30802ec86d91ca9602365636912f))

## [0.1.30](https://github.com/pksorensen/vibecast/compare/v0.1.29...v0.1.30) (2026-06-11)


### Bug Fixes

* re-release so full-size binaries land in the agentics.dk store ([bf78716](https://github.com/pksorensen/vibecast/commit/bf78716890bda257b17960bde1602aa9a58df28d))

## [0.1.29](https://github.com/pksorensen/vibecast/compare/v0.1.28...v0.1.29) (2026-06-11)


### Features

* publish standalone binaries to the agentics.dk release store ([b955a56](https://github.com/pksorensen/vibecast/commit/b955a56191be2e4656b34740c3787107b5d4785a))

## [0.1.28](https://github.com/pksorensen/vibecast/compare/v0.1.27...v0.1.28) (2026-06-09)


### Features

* **hooks:** incremental assistant_response + model/effort flag builders ([5706522](https://github.com/pksorensen/vibecast/commit/5706522678a37331d66ed8f8caab0b8d761a09aa))

## [0.1.27](https://github.com/pksorensen/vibecast/compare/v0.1.26...v0.1.27) (2026-06-06)


### Features

* **hooks:** emit assistant_response per text block incrementally ([#8](https://github.com/pksorensen/vibecast/issues/8)) ([61d2acf](https://github.com/pksorensen/vibecast/commit/61d2acff79252138c3374156e45af4b6938bfc78))

## [0.1.26](https://github.com/pksorensen/vibecast/compare/v0.1.25...v0.1.26) (2026-06-06)


### Features

* **stream:** add model and effort flag builders with tests ([9ad6c29](https://github.com/pksorensen/vibecast/commit/9ad6c29c8d4d3d94cd8ad409faf06b60898b1520))

## [0.1.25](https://github.com/pksorensen/vibecast/compare/v0.1.24...v0.1.25) (2026-06-05)


### Features

* **stream:** auto-update Claude to latest once per session before first spawn ([8d13491](https://github.com/pksorensen/vibecast/commit/8d134918a7aa7acb4a0a36353532689f584b1b22))

## [0.1.24](https://github.com/pksorensen/vibecast/compare/v0.1.23...v0.1.24) (2026-06-05)


### Features

* **hooks:** block broad process-kills that terminate the agent's own session ([8de4f39](https://github.com/pksorensen/vibecast/commit/8de4f39cdc388dbca71796eace9d94ab8a8711f8))


### Bug Fixes

* **broadcast:** stop stale answer replay from killing job-mode runs at the trust dialog ([e51049f](https://github.com/pksorensen/vibecast/commit/e51049f90ec286932753e74edc02157cb79bdfe2))

## [0.1.23](https://github.com/pksorensen/vibecast/compare/v0.1.22...v0.1.23) (2026-05-28)


### Features

* **broadcast, stream, types, util:** enhance error tracking and UUID validation for session management ([0251b82](https://github.com/pksorensen/vibecast/commit/0251b82e24478898a5eeb9ab543eb45a4083c2eb))


### Bug Fixes

* **broadcast:** skip localhost URLs in chat fanout ([e4d8661](https://github.com/pksorensen/vibecast/commit/e4d866161c7d470af300c13ea96005c12faafbdb))
* **stream:** hide tmux status bar on viewer group session ([5672fea](https://github.com/pksorensen/vibecast/commit/5672fea1458e7b600a39292262d28e0e1b3ad2f9))

## [0.1.22](https://github.com/pksorensen/vibecast/compare/v0.1.21...v0.1.22) (2026-05-06)


### Features

* **stream:** simplify environment variable injection and remove unused vibegame struct ([2993bd7](https://github.com/pksorensen/vibecast/commit/2993bd767e5fa39927c34189b52ab1e31a5fad1b))
* **vibegame:** add --attr/--plugin flags, vibegame env injection, and InjectPluginMCP ([a66c6df](https://github.com/pksorensen/vibecast/commit/a66c6df565e586c42d8c5edcf950888b0a1b43b3))

## [0.1.21](https://github.com/pksorensen/vibecast/compare/v0.1.20...v0.1.21) (2026-05-02)


### Bug Fixes

* **npm:** track wrapper package.json (gitignore over-match) ([b4529bd](https://github.com/pksorensen/vibecast/commit/b4529bd8b18b05c353e3f62e4c73485b34ad1099))

## [0.1.20](https://github.com/pksorensen/vibecast/compare/v0.1.19...v0.1.20) (2026-05-02)


### Features

* add system prompt logging and cycle agent functionality ([1f1cd09](https://github.com/pksorensen/vibecast/commit/1f1cd0969dbd7e576ee7949fba06027541489d30))
* **broadcast:** show PIN + /join URL alongside LINK in TUI ([654c8fe](https://github.com/pksorensen/vibecast/commit/654c8fecc15c755165af133fae40faa01f49dc3c))
* **docs:** simplify README for end users; move technicals to docs/ ([c392d3b](https://github.com/pksorensen/vibecast/commit/c392d3bb5b20126fa81821a535918b0ebfd6e334))
* enhance hook commands and add task management hooks ([a03a07c](https://github.com/pksorensen/vibecast/commit/a03a07cd94bec248a1798d04d62670dec2913a8c))
* enhance session management and telemetry integration for Claude Code ([6470788](https://github.com/pksorensen/vibecast/commit/6470788aaf90ac8ecf02d22d8d6fd1da25b32507))
* **hooks:** subagentPromptAppendix via SubagentStart hook ([f9a7b4a](https://github.com/pksorensen/vibecast/commit/f9a7b4acb996a4db4311fb71220e2076883b5762))
* **hooks:** update hooks, mcp serve, and stream with plugin support ([d470f56](https://github.com/pksorensen/vibecast/commit/d470f5668125207a63cd40cc2ca24325a0f85811))
* released code opensource ([5d8240a](https://github.com/pksorensen/vibecast/commit/5d8240a1bddce068bc1186689b0f583c48583c84))
* **viewers:** add RunViewers command to display current viewer count ([677469c](https://github.com/pksorensen/vibecast/commit/677469c6f324fb4f0d06138392ccb161136d3a39))


### Bug Fixes

* **otel:** rename vibecast.session_id → vibecast.stream_id in OTEL_RESOURCE_ATTRIBUTES ([35d340d](https://github.com/pksorensen/vibecast/commit/35d340d9408331f64e7c07163ec43dfa7336d99a))
* **stream:** propagate AGENTICS_PROXY_* env vars into tmux session ([7fea32d](https://github.com/pksorensen/vibecast/commit/7fea32d4abf6b658f063f7ab1425d3866fc950fa))

## [0.1.19](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.18...vibecast-v0.1.19) (2026-03-29)


### Features

* implement terminal snapshot handling and telemetry display in live sessions ([40f1397](https://github.com/pksorensen/agentic-live-www/commit/40f1397b73d1816b2d41f4b05a168618a69711a3))

## [0.1.18](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.17...vibecast-v0.1.18) (2026-03-29)


### Features

* implement submission tracking and status reporting for vibecheck analysis ([181c339](https://github.com/pksorensen/agentic-live-www/commit/181c339432ab00d52449d820cf5b43dcb21efdd2))

## [0.1.17](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.16...vibecast-v0.1.17) (2026-03-29)


### Features

* enhance hooks and session handling with job mode enforcement and commit log retrieval ([e5e399c](https://github.com/pksorensen/agentic-live-www/commit/e5e399cb82127770ee6fbb8a9d987c69ab1c7692))

## [0.1.16](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.15...vibecast-v0.1.16) (2026-03-29)


### Features

* add artifact management and repository file browsing features ([3196b9e](https://github.com/pksorensen/agentic-live-www/commit/3196b9eba3d9fbfdcb91b491a81b3f093628b775))

## [0.1.15](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.14...vibecast-v0.1.15) (2026-03-29)


### Features

* update build script to ensure claude-plugin is copied next to vibecast binaries ([ffd9b1a](https://github.com/pksorensen/agentic-live-www/commit/ffd9b1a386570a1387c28f52c85e2f5297105779))

## [0.1.14](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.13...vibecast-v0.1.14) (2026-03-28)


### Features

* add dev tunnel support and job requeue functionality ([76766da](https://github.com/pksorensen/agentic-live-www/commit/76766da5743277e9438546a9ef29bbdcb6c89623))
* enhance URL detection and handling in broadcast and metadata APIs ([14f1443](https://github.com/pksorensen/agentic-live-www/commit/14f1443e3109cf4ad131e0e3e51e6615bc0826ae))

## [0.1.13](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.12...vibecast-v0.1.13) (2026-03-26)


### Features

* implement stage repository management and automation ([98dec3c](https://github.com/pksorensen/agentic-live-www/commit/98dec3c5c2d80b80cd1957e903bfa0ed4a0a32e0))

## [0.1.12](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.11...vibecast-v0.1.12) (2026-03-15)


### Features

* Add functions for reading and appending OTEL events in the store ([8f2fecb](https://github.com/pksorensen/agentic-live-www/commit/8f2fecb31bdcd6d8385451027163c41a76c4ff8b))
* Add idle and max timeout properties to Agent Definition in agentics-store ([8f2fecb](https://github.com/pksorensen/agentic-live-www/commit/8f2fecb31bdcd6d8385451027163c41a76c4ff8b))
* Create Tic-Tac-Toe game logic with state management and move validation ([8f2fecb](https://github.com/pksorensen/agentic-live-www/commit/8f2fecb31bdcd6d8385451027163c41a76c4ff8b))
* Define types for Agent Race game including resources, players, and game state ([8f2fecb](https://github.com/pksorensen/agentic-live-www/commit/8f2fecb31bdcd6d8385451027163c41a76c4ff8b))
* Extend WebSocket relay to handle project events and game state updates ([8f2fecb](https://github.com/pksorensen/agentic-live-www/commit/8f2fecb31bdcd6d8385451027163c41a76c4ff8b))
* Implement Agent Race game engine with game state management, player actions, and resource handling ([8f2fecb](https://github.com/pksorensen/agentic-live-www/commit/8f2fecb31bdcd6d8385451027163c41a76c4ff8b))
* Implement OTEL aggregation for processing and summarizing telemetry data ([8f2fecb](https://github.com/pksorensen/agentic-live-www/commit/8f2fecb31bdcd6d8385451027163c41a76c4ff8b))
* Introduce project events system with WebSocket support for real-time updates ([8f2fecb](https://github.com/pksorensen/agentic-live-www/commit/8f2fecb31bdcd6d8385451027163c41a76c4ff8b))


### Bug Fixes

* Enhance masking utility to include runner tokens ([8f2fecb](https://github.com/pksorensen/agentic-live-www/commit/8f2fecb31bdcd6d8385451027163c41a76c4ff8b))
* Update TypeScript configuration to include new game module ([8f2fecb](https://github.com/pksorensen/agentic-live-www/commit/8f2fecb31bdcd6d8385451027163c41a76c4ff8b))

## [0.1.11](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.10...vibecast-v0.1.11) (2026-02-28)


### Features

* add "sync" command and implement sync functionality for session data ([c89beae](https://github.com/pksorensen/agentic-live-www/commit/c89beaee651a59b2f1b00014c9e3fcfbddf59b72))
* add SettingsPanel component for stream session management ([ec5a1cc](https://github.com/pksorensen/agentic-live-www/commit/ec5a1cc7e168a4a2254a7bda604d25cc5a61d078))

## [0.1.10](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.9...vibecast-v0.1.10) (2026-02-27)


### Features

* add live session management and voting system ([0d1c1f8](https://github.com/pksorensen/agentic-live-www/commit/0d1c1f82aba5ce50b354091ca8a061682f19cef8))

## [0.1.9](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.8...vibecast-v0.1.9) (2026-02-26)


### Features

* add JoinPage component for entering live session invite codes ([717a6c4](https://github.com/pksorensen/agentic-live-www/commit/717a6c403b589faa1389306cba9cce72e9169da8))

## [0.1.8](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.7...vibecast-v0.1.8) (2026-02-26)


### Bug Fixes

* update release workflow and improve package description for vibecast ([e6568de](https://github.com/pksorensen/agentic-live-www/commit/e6568de5649593303ab93ff4ef64b7a9153b62fa))

## [0.1.7](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.6...vibecast-v0.1.7) (2026-02-26)


### Bug Fixes

* update release workflow to improve PR handling and add repository info to package.json files ([bcab192](https://github.com/pksorensen/agentic-live-www/commit/bcab1920781579fcbbe3f76e05559c88cb06255c))

## [0.1.6](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.5...vibecast-v0.1.6) (2026-02-26)


### Bug Fixes

* add id-token permission for publish-cli job and enable provenance for npm publish ([3af1311](https://github.com/pksorensen/agentic-live-www/commit/3af131154a7dd1f56d162ad669302c3524be0013))

## [0.1.5](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.4...vibecast-v0.1.5) (2026-02-26)


### Features

* Implement windowing components and social media integration ([3b3539e](https://github.com/pksorensen/agentic-live-www/commit/3b3539e8dc4f69944b82cedefb2de9179ce811f0))

## [0.1.4](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.3...vibecast-v0.1.4) (2026-02-16)


### Features

* **auth:** integrate Keycloak authentication with NextAuth and JWT validation ([cd242c5](https://github.com/pksorensen/agentic-live-www/commit/cd242c52932d50959e94af8d49c6be8d3dced823))
* **masking:** implement sensitive data masking for terminal output ([cd242c5](https://github.com/pksorensen/agentic-live-www/commit/cd242c52932d50959e94af8d49c6be8d3dced823))
* **store:** create user data store with session and project management ([cd242c5](https://github.com/pksorensen/agentic-live-www/commit/cd242c52932d50959e94af8d49c6be8d3dced823))


### Bug Fixes

* **ws-relay:** enhance WebSocket relay with authentication and state restoration ([cd242c5](https://github.com/pksorensen/agentic-live-www/commit/cd242c52932d50959e94af8d49c6be8d3dced823))

## [0.1.3](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.2...vibecast-v0.1.3) (2026-02-15)


### Features

* **cli:** add transition animation and update UI feedback during stream operations ([cbe4623](https://github.com/pksorensen/agentic-live-www/commit/cbe4623d5e3b3603b677584a62692d994ff4b1f0))

## [0.1.2](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.1...vibecast-v0.1.2) (2026-02-15)


### Features

* **cli:** add CRT retro terminal frame UI and fix website build ([50798ca](https://github.com/pksorensen/agentic-live-www/commit/50798cae6d820f7aed04ca3b91e5f5c30d5b50b1))

## [0.1.1](https://github.com/pksorensen/agentic-live-www/compare/vibecast-v0.1.0...vibecast-v0.1.1) (2026-02-14)


### Features

* add health check API route for lives service ([99376fe](https://github.com/pksorensen/agentic-live-www/commit/99376fe041380fb379e9370a28c6ab5a57fe939d))
* add wait-for-text script for tmux pane monitoring ([99376fe](https://github.com/pksorensen/agentic-live-www/commit/99376fe041380fb379e9370a28c6ab5a57fe939d))
* create server.mjs for handling WebSocket connections and broadcasting ([99376fe](https://github.com/pksorensen/agentic-live-www/commit/99376fe041380fb379e9370a28c6ab5a57fe939d))
* implement live stream page with terminal and chat functionality ([99376fe](https://github.com/pksorensen/agentic-live-www/commit/99376fe041380fb379e9370a28c6ab5a57fe939d))
* implement terminal output masking in masking.mjs ([99376fe](https://github.com/pksorensen/agentic-live-www/commit/99376fe041380fb379e9370a28c6ab5a57fe939d))
* update Dockerfile to use custom server and install ws dependency ([99376fe](https://github.com/pksorensen/agentic-live-www/commit/99376fe041380fb379e9370a28c6ab5a57fe939d))
