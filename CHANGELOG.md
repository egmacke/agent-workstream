# Changelog

## [1.4.0](https://github.com/egmacke/agent-workstream/compare/v1.3.0...v1.4.0) (2026-12-09)


### Features

* log the GitHub CLI in for agents from the session panel ([#37](https://github.com/egmacke/agent-workstream/issues/37)) ([bbb82f7](https://github.com/egmacke/agent-workstream/commit/bbb82f74edaa099e7d36609adb09441a4718a67f))
* render agent replies as markdown with highlighted code ([#35](https://github.com/egmacke/agent-workstream/issues/35)) ([5b3b285](https://github.com/egmacke/agent-workstream/commit/5b3b2854516d543a63567da2b09eb8021dd8881a))

## [1.3.0](https://github.com/egmacke/agent-workstream/compare/v1.2.1...v1.3.0) (2026-12-09)


### Features

* answer agent questions and approvals from the keyboard ([ee93894](https://github.com/egmacke/agent-workstream/commit/ee9389407b16be6cbb9b9ec1d655e17509fc70e1))
* hide all of an epic's stories from your focus ([#31](https://github.com/egmacke/agent-workstream/issues/31)) ([906dd40](https://github.com/egmacke/agent-workstream/commit/906dd40f0f12d067798afa057eeb70b4e35936e3))
* name sessions after their ticket and rename them in place ([ee93894](https://github.com/egmacke/agent-workstream/commit/ee9389407b16be6cbb9b9ec1d655e17509fc70e1))

## [1.2.1](https://github.com/egmacke/agent-workstream/compare/v1.2.0...v1.2.1) (2026-12-09)


### Bug fixes

* stop agent messages in the session console showing as a fixed side panel ([#29](https://github.com/egmacke/agent-workstream/issues/29)) ([9111776](https://github.com/egmacke/agent-workstream/commit/9111776641f4ad2b0353271c1d45c0517c490fa0))

## [1.2.0](https://github.com/egmacke/agent-workstream/compare/v1.1.0...v1.2.0) (2026-12-08)


### Features

* focus step menu and full cards in place ([#27](https://github.com/egmacke/agent-workstream/issues/27)) ([4d06de5](https://github.com/egmacke/agent-workstream/commit/4d06de51521dccfc1d8b6d738020e867f2b6a7eb))

## [1.1.0](https://github.com/egmacke/agent-workstream/compare/v1.0.0...v1.1.0) (2026-12-08)


### Features

* collapsible settings sections with one layout across tabs ([#26](https://github.com/egmacke/agent-workstream/issues/26)) ([d4425e1](https://github.com/egmacke/agent-workstream/commit/d4425e1752f0a6ba8792f74b60a39dce5554f6d9))
* discover instances on the local network and pair them with a PIN ([#21](https://github.com/egmacke/agent-workstream/issues/21)) ([ec54c48](https://github.com/egmacke/agent-workstream/commit/ec54c4877dd36ab8899c44bb85f9baf38a466d1a))
* show started stories as focus steps and let skip put them on hold ([#22](https://github.com/egmacke/agent-workstream/issues/22)) ([de25ccf](https://github.com/egmacke/agent-workstream/commit/de25ccf17c3c98a6e203e1b9540855bc34298162))


### Bug fixes

* stop pinning releases to 1.0.0 ([#24](https://github.com/egmacke/agent-workstream/issues/24)) ([66c4647](https://github.com/egmacke/agent-workstream/commit/66c4647cacd3eb5bf28561dfcc862cbdbabd8090))
* unpack the release archive in install.sh ([#19](https://github.com/egmacke/agent-workstream/issues/19)) ([0737f6a](https://github.com/egmacke/agent-workstream/commit/0737f6af6ee055c8822b87ab0d9a0044ad8f0d56))

## [1.0.0](https://github.com/egmacke/agent-workstream/compare/v0.1.0...v1.0.0) (2026-12-07)


### ⚠ BREAKING CHANGES

* the command is now agent-workstream and environment variables are AGENT_WORKSTREAM_*; the old names keep working only through the compatibility above. Network sign-ins are lost once because the cookie name changed.

### Features

* publish releases with prebuilt builds, an installer and update checks ([d7a830d](https://github.com/egmacke/agent-workstream/commit/d7a830d6308ebf692b42f3c364a56d041c2e23d5))
* rename the project to agent-workstream ([6c03610](https://github.com/egmacke/agent-workstream/commit/6c036104444628bac5c6274a150cc7dfd5589441))


### Internal changes

* remove the unused flow view ([e2855ed](https://github.com/egmacke/agent-workstream/commit/e2855ed8188ccd2bca99a46e76fa502238353f4e)), closes [#12](https://github.com/egmacke/agent-workstream/issues/12)
