# PQ-Chain test run

- started: 2026-12-04 21:29:17 +0800
- git: 071ba74
- machine: Intel(R) Core(TM) i7-6700HQ CPU @ 2.60GHz, 8 CPUs, go1.25.5

| test | result | duration | checks passed | evidence |
| --- | --- | --- | --- | --- |
| 01_unit | PASS | 411s | 33 / 33 | [01_unit.log](01_unit.log) |
| 02_crypto | PASS | 76s | 526 / 526 | [02_crypto.log](02_crypto.log) |
| 03_m1_transfer | PASS | 30s | 8 / 8 | [03_m1_transfer.log](03_m1_transfer.log) |
| 04_m2_p2p | PASS | 21s | 8 / 8 | [04_m2_p2p.log](04_m2_p2p.log) |
| 05_m3_bft_faults | PASS | 198s | 13 / 13 | [05_m3_bft_faults.log](05_m3_bft_faults.log) |
| 06_m3_valset_live | PASS | 27s | 11 / 11 | [06_m3_valset_live.log](06_m3_valset_live.log) |
| 07_m4_contracts | PASS | 38s | 11 / 11 | [07_m4_contracts.log](07_m4_contracts.log) |
| 08_m5_js_sdk | PASS | 36s | 4 / 4 | [08_m5_js_sdk.log](08_m5_js_sdk.log) |
| 09_bench_tps | PASS | 466s | 10 / 10 | [09_bench_tps.log](09_bench_tps.log) |
| 10_storage | PASS | (separate run on 19944d9) | 7 / 7 | [10_storage.log](10_storage.log) |

- finished: 2026-12-04 21:51:00 +0800
- overall: **ALL PASSED** (9 tests)
- note: 10_storage was added after the full run and executed separately on commit 19944d9 (storage optimisation).
