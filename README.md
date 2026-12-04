# PQ-Chain — 纯抗量子链（M1）

全部签名仅使用 NIST FIPS 205 **SLH-DSA**（纯 hash），地址 20 字节兼容 EVM，复用 go-ethereum 的 StateDB / trie / rlp / rpc。

## M1 已完成
- `crypto/pq`：SLH-DSA-SHAKE-128s/128f 封装（CIRCL）、地址派生、域分离、Argon2id+AES-256-GCM keystore
- `crypto/pq/osslref`：OpenSSL ≥3.5 交叉校验（`-tags openssl`，双向互验 + 确定性签名逐字节一致）
- `core`：PQ 交易/区块/收据、genesis、原生转账执行、Pebble 持久化、区块验证
- `txpool`：先做廉价检查再验签、nonce 排序、按价格合并、替换需 +10%
- `miner`：按 genesis 验证者轮流出块（M3 替换为 BFT）
- `rpcapi`：eth_* 子集 + `pq_chainInfo` / `pq_getValidators`
- `cmd/pqnode`、`cmd/pqwallet`

## M2 已完成：抗量子 P2P（方案 C，零格密码）
- `p2p`：长度前缀帧 + 两种链路
  - **可信链路**（验证者↔验证者、验证者↔哨兵）：Hello 先用 HMAC-SHA3(PSK) 认证 → 发起方先用 SLH-DSA 节点密钥签握手记录、响应方验证后再签 → 会话密钥 HKDF-SHA3(PSK, 记录) → AES-256-GCM
  - **公网链路**：明文，依赖交易签名 / 区块 seal 保证内容可信
- 区块同步（GetBlocks 批量下载）、NewBlock / Txs 广播、定期 Status
- `pqwallet nodekey` / `pqwallet psk`；`devnet` 自动生成节点密钥与 PSK

### 多节点示例
```bash
# 验证者 0（只接受白名单里的可信节点）
pqnode --datadir v0 --genesis devnet/genesis.json --validator-key devnet/validator0/UTC--*.json \
  --password-file devnet/password.txt --nodekey devnet/validator0/nodekey --psk-file devnet/psk.txt \
  --trusted-ids <验证者1节点ID>,<哨兵节点ID> --p2p 0.0.0.0:31000
# 哨兵：可信链路连验证者，公网端口对外
pqnode --datadir sentry --genesis devnet/genesis.json --psk-file devnet/psk.txt \
  --peers <验证者0节点ID>@host:31000 --p2p 0.0.0.0:31002
# 普通节点：公网连哨兵
pqnode --datadir full --genesis devnet/genesis.json --peers sentry-host:31002
```

## 快速开始
```bash
go build -o bin/ ./cmd/...
./bin/pqwallet devnet --out devnet --validators 1 --accounts 2 --period 5
./bin/pqnode --datadir devnet/data --genesis devnet/genesis.json \
  --validator-key devnet/validator0/UTC--*.json --password-file devnet/password.txt
./bin/pqwallet transfer --key devnet/keystore/<file>.json --password-file devnet/password.txt \
  --to 0x... --value 1.5 --wait
./bin/pqwallet balance 0x...
```

## 测试
```bash
go test ./...
go test -tags openssl ./crypto/pq/osslref/     # 需要 OpenSSL >= 3.5 运行库
go test -run xxx -bench . ./crypto/pq/
```

## 实测性能（i7-6700HQ）
| | 签名 | 验签 | 签名大小 |
|---|---|---|---|
| SLH-DSA-SHAKE-128s（用户） | ~1.35 s | ~1.4 ms | 7,856 B |
| SLH-DSA-SHAKE-128f（验证者） | ~65 ms | ~3.8 ms | 17,088 B |

## 参数
- 转账 gas = 21000 + 3000（SLH-DSA 验签附加）= 24000
- 区块上限 4 MB，单笔交易上限 128 KB
- M1 暂不支持合约（`to` 为空或带 data 的交易会被拒绝），EVM 在 M4 接入
