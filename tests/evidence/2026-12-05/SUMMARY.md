# PQ-Chain test run

- started: 2026-12-05 00:02:46 +0800
- git: 8dab12b (branch docs/explorer-design; code identical to main 4c58d6a, differs only in docs/explorer-design.md)
- machine: Intel(R) Core(TM) i7-6700HQ CPU @ 2.60GHz, 8 CPUs, go1.25.5

| test | result | duration | checks passed | evidence |
| --- | --- | --- | --- | --- |
| 01_unit | PASS | 874s | 36 / 36 | [01_unit.log](01_unit.log) |
| 02_crypto | PASS | 75s | 526 / 526 | [02_crypto.log](02_crypto.log) |
| 03_m1_transfer | PASS | 31s | 9 / 9 | [03_m1_transfer.log](03_m1_transfer.log) |
| 04_m2_p2p | PASS | 21s | 8 / 8 | [04_m2_p2p.log](04_m2_p2p.log) |
| 05_m3_bft_faults | PASS | 198s | 13 / 13 | [05_m3_bft_faults.log](05_m3_bft_faults.log) |
| 06_m3_valset_live | PASS | 27s | 11 / 11 | [06_m3_valset_live.log](06_m3_valset_live.log) |
| 07_m4_contracts | PASS | 38s | 11 / 11 | [07_m4_contracts.log](07_m4_contracts.log) |
| 08_m5_js_sdk | PASS | 34s | 4 / 4 | [08_m5_js_sdk.log](08_m5_js_sdk.log) |
| 09_bench_tps | PASS | 462s | 10 / 10 | [09_bench_tps.log](09_bench_tps.log) |
| 10_storage | PASS | 86s | 7 / 7 | [10_storage.log](10_storage.log) |
| 11_m6_incentives | PASS | 116s | 23 / 23 | [11_m6_incentives.log](11_m6_incentives.log) |

- finished: 2026-12-05 00:35:28 +0800
- overall: **ALL PASSED** (11 tests)
