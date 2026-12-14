// PQ-Chain JS SDK.
//
// The cryptography (SLH-DSA / FIPS 205 via Cloudflare CIRCL), address
// derivation, keystore format and transaction encoding come from the node's
// own Go code compiled to WebAssembly (pqchain.wasm), so JS and the chain can
// never disagree on an encoding.
//
//   import { loadPQ, PQWallet, PQProvider } from "pqchain-sdk";
//   await loadPQ();
//   const provider = new PQProvider("http://127.0.0.1:8545");   // reads txs/blocks too
//   const wallet = await PQWallet.fromKeystore(json, password, provider);
//   const token = new ethers.Contract(addr, abi, wallet);
//   await (await token.transfer(to, 10n)).wait();
import {
  AbstractSigner, JsonRpcProvider, Signature, TransactionResponse, getAddress, hexlify, keccak256, toBeHex, toUtf8Bytes,
} from "ethers";

let ready = null;

/** Load the WASM core once (Node or browser). */
export function loadPQ(wasmSource) {
  if (ready) return ready;
  ready = (async () => {
    if (typeof globalThis.Go === "undefined") {
      await import("./wasm_exec.js");
    }
    const go = new globalThis.Go();
    let bytes = wasmSource;
    if (!bytes) {
      const url = new URL("./pqchain.wasm", import.meta.url);
      if (typeof process !== "undefined" && process.versions?.node) {
        const fs = await import("node:fs/promises");
        bytes = await fs.readFile(url);
      } else {
        bytes = await (await fetch(url)).arrayBuffer();
      }
    }
    const initialized = new Promise((resolve) => { globalThis.__pqchainReady = resolve; });
    const { instance } = await WebAssembly.instantiate(bytes, go.importObject);
    go.run(instance); // never resolves: the Go runtime stays alive
    await initialized;
    return globalThis.pqchain;
  })();
  return ready;
}

function core() {
  if (!globalThis.pqchain) throw new Error("pqchain-sdk: call await loadPQ() first");
  return globalThis.pqchain;
}

function unwrap(r) {
  if (r && typeof r === "object" && "error" in r) throw new Error("pqchain: " + r.error);
  return r;
}

export const ALG_128S = "SLH-DSA-SHAKE-128s"; // default for users
export const ALG_128F = "SLH-DSA-SHAKE-128f"; // faster signing, larger signatures
export const ALG_ID = { [ALG_128S]: 1, [ALG_128F]: 2 };

/** Base of the FIPS 205 context used by the SLH-DSA verify precompile (0x..0901). */
export const DOMAIN_EVM = "PQCHAIN/EVM/v1";
/** Context the precompile verifies under on a given chain: "PQCHAIN/EVM/v1/<chainId>". */
export function domainEVM(chainId) {
  if (chainId === undefined || chainId === null) throw new Error("domainEVM: chainId required");
  return `${DOMAIN_EVM}/${BigInt(chainId).toString()}`;
}
export const SLHDSA_VERIFY_PRECOMPILE = "0x0000000000000000000000000000000000000901";

/** An SLH-DSA key. Signing is CPU-heavy (128s: ~1-3 s) and synchronous. */
export class PQKey {
  constructor(info) {
    this.alg = info.alg;
    this.address = getAddress(info.address);
    this.publicKey = info.publicKey;
    this.privateKey = info.privateKey;
  }
  static generate(alg = ALG_128S) { return new PQKey(unwrap(core().generateKey(alg))); }
  static fromSeed(seedHex, alg = ALG_128S) { return new PQKey(unwrap(core().keyFromSeed(alg, seedHex))); }
  static fromPrivateKey(privateKeyHex, alg = ALG_128S) {
    // Round-trip through a throwaway keystore-free path: derive info from the raw key.
    const k = unwrap(core().encryptKeystore(alg, privateKeyHex, ""));
    return new PQKey(unwrap(core().decryptKeystore(k, "")));
  }
  /** Decrypt a pqwallet keystore (Argon2id + AES-256-GCM). */
  static fromKeystore(json, password) {
    return new PQKey(unwrap(core().decryptKeystore(typeof json === "string" ? json : JSON.stringify(json), password)));
  }
  toKeystore(password) { return unwrap(core().encryptKeystore(this.alg, this.privateKey, password)); }

  /** Sign raw bytes under a FIPS 205 context string. */
  sign(domain, messageHex) { return unwrap(core().sign(this.alg, this.privateKey, domain, messageHex)); }

  /** Signature a contract on chain `chainId` can check with PQVerify.verify(...). */
  signForContract(message32Hex, chainId) { return this.sign(domainEVM(chainId), message32Hex); }

  /** Sign a PQ-Chain transaction; returns {raw, hash, from, size}. */
  signTransaction(tx) {
    return unwrap(core().signTransaction(this.alg, this.privateKey, {
      chainId: String(tx.chainId), nonce: String(tx.nonce ?? 0), gasPrice: String(tx.gasPrice ?? 0),
      gas: String(tx.gasLimit ?? tx.gas), to: tx.to ?? null, value: String(tx.value ?? 0), data: tx.data ?? "0x",
    }));
  }
}

export function verify(alg, publicKeyHex, domain, messageHex, signatureHex) {
  return unwrap(core().verify(alg, publicKeyHex, domain, messageHex, signatureHex));
}
export function addressOf(alg, publicKeyHex) { return getAddress(unwrap(core().addressOf(alg, publicKeyHex))); }
export function decodeTransaction(rawHex) { return unwrap(core().decodeTransaction(rawHex)); }

/** Bytes a contract passes to the precompile: alg || msg || pubkey || sig. */
export function precompileInput(alg, message32Hex, publicKeyHex, signatureHex) {
  return hexlify(new Uint8Array([
    ALG_ID[alg], ...hexToBytes(message32Hex), ...hexToBytes(publicKeyHex), ...hexToBytes(signatureHex),
  ]));
}

function hexToBytes(h) {
  h = h.startsWith("0x") ? h.slice(2) : h;
  const out = new Uint8Array(h.length / 2);
  for (let i = 0; i < out.length; i++) out[i] = parseInt(h.substr(i * 2, 2), 16);
  return out;
}

// SLH-DSA transactions have no ECDSA v/r/s; ethers' TransactionResponse
// requires a Signature object, so we attach this inert placeholder.
const NO_ECDSA = Signature.from({ r: "0x" + "00".repeat(31) + "01", s: "0x" + "00".repeat(31) + "01", v: 27 });

// ---- reading PQ transactions and blocks with ethers -----------------------
// Node responses differ from Ethereum in ways ethers v6 rejects:
//   - transactions carry no ECDSA v/r/s ("missing r"), and
//     eth_getTransactionByHash returns the SLH-DSA signature as "signature",
//     which ethers parses as a 65-byte ECDSA signature ("invalid raw
//     signature length");
//   - blocks have no difficulty ("invalid value for value.difficulty").
// normalizeTx / normalizeBlock fill in the inert NO_ECDSA placeholder
// (r = s = 1, v = 27, not a valid ECDSA signature), move the SLH-DSA
// signature to pqSignature, and set difficulty 0. The real PQ fields (sigAlg,
// publicKey, pqSignature) are kept. The PQ browser wallet applies the same
// rewrite to what it returns to pages.
const ONE32 = "0x" + "00".repeat(31) + "01";
export function normalizeTx(tx) {
  if (!tx || typeof tx !== "object") return tx;
  let out = tx;
  if (typeof tx.signature === "string" && tx.signature.length !== 132) {
    const { signature, ...rest } = tx;
    out = { ...rest, pqSignature: signature };
  }
  if (out.r === undefined) out = { ...out, v: "0x1b", r: ONE32, s: ONE32 };
  return out;
}
export function normalizeBlock(b) {
  if (!b || typeof b !== "object") return b;
  const out = { ...b };
  if (out.difficulty == null) out.difficulty = "0x0";
  if (Array.isArray(out.transactions)) out.transactions = out.transactions.map(normalizeTx);
  return out;
}
const TX_METHODS = new Set(["eth_getTransactionByHash", "eth_getTransactionByBlockHashAndIndex", "eth_getTransactionByBlockNumberAndIndex"]);
const BLOCK_METHODS = new Set(["eth_getBlockByNumber", "eth_getBlockByHash"]);
/** Rewrite a JSON-RPC result of `method` so ethers v6 can parse it. */
export function normalizeResult(method, result) {
  if (TX_METHODS.has(method)) return normalizeTx(result);
  if (BLOCK_METHODS.has(method)) return normalizeBlock(result);
  return result;
}

/**
 * ethers v6 JsonRpcProvider for PQ-Chain: identical, except that
 * getTransaction / getBlock(n, true) and friends parse PQ transactions and
 * blocks (see normalizeResult). Use it in place of ethers.JsonRpcProvider.
 */
export class PQProvider extends JsonRpcProvider {
  async _send(payload) {
    const res = await super._send(payload);
    const reqs = Array.isArray(payload) ? payload : [payload];
    const byId = new Map(reqs.map((q) => [q.id, q.method]));
    return res.map((r) => ("result" in r && byId.has(r.id) ? { ...r, result: normalizeResult(byId.get(r.id), r.result) } : r));
  }
}

/**
 * ethers v6 Signer backed by an SLH-DSA key. Works with ethers.Contract and
 * ContractFactory (deploy, calls, events). ECDSA-only operations
 * (signMessage / signTypedData / EIP-2612 permit) are not available: use
 * signForContract() with the PQVerify precompile instead.
 */
export class PQWallet extends AbstractSigner {
  constructor(key, provider = null) {
    super(provider);
    this.key = key;
  }
  static async fromKeystore(json, password, provider) {
    await loadPQ();
    return new PQWallet(PQKey.fromKeystore(json, password), provider);
  }
  static async generate(provider, alg = ALG_128S) {
    await loadPQ();
    return new PQWallet(PQKey.generate(alg), provider);
  }
  get address() { return this.key.address; }
  async getAddress() { return this.key.address; }
  connect(provider) { return new PQWallet(this.key, provider); }

  async populatePQ(tx) {
    const p = this.provider;
    if (!p) throw new Error("PQWallet: no provider");
    const from = this.key.address;
    const out = {
      chainId: tx.chainId ?? (await p.getNetwork()).chainId,
      nonce: tx.nonce ?? (await p.getTransactionCount(from, "pending")),
      gasPrice: tx.gasPrice ?? BigInt(await p.send("eth_gasPrice", [])),
      to: tx.to ? await resolve(tx.to) : null,
      value: tx.value ?? 0n,
      data: tx.data ? hexlify(tx.data) : "0x",
    };
    if (tx.gasLimit != null) {
      out.gasLimit = tx.gasLimit;
    } else {
      const est = await p.estimateGas({ from, to: out.to ?? undefined, data: out.data, value: out.value });
      out.gasLimit = est + est / 5n; // 20% headroom
    }
    return out;
  }

  async signTransaction(tx) {
    const full = await this.populatePQ(tx);
    return this.key.signTransaction(full).raw;
  }

  async sendTransaction(tx) {
    const full = await this.populatePQ(tx);
    const signed = this.key.signTransaction(full);
    const hash = await this.provider.send("eth_sendRawTransaction", [signed.raw]);
    return new TransactionResponse({
      blockNumber: null, blockHash: null, hash, index: 0, type: 0,
      to: full.to, from: this.key.address, nonce: Number(full.nonce),
      gasLimit: BigInt(full.gasLimit), gasPrice: BigInt(full.gasPrice),
      maxPriorityFeePerGas: null, maxFeePerGas: null, data: full.data, value: BigInt(full.value),
      chainId: BigInt(full.chainId), signature: NO_ECDSA, accessList: null,
    }, this.provider);
  }

  async signMessage() {
    throw new Error("PQWallet: ECDSA message signing does not exist on PQ-Chain; use key.signForContract(hash)");
  }
  async signTypedData() {
    throw new Error("PQWallet: EIP-712 signing (ECDSA) is not supported; use key.signForContract(hash)");
  }

  /** keccak256 of a UTF-8 string, signed for PQVerify.verify on the provider's chain. */
  async signTextForContract(text) {
    if (!this.provider) throw new Error("signTextForContract needs a provider (for the chain id)");
    const { chainId } = await this.provider.getNetwork();
    const h = keccak256(toUtf8Bytes(text));
    return { hash: h, signature: this.key.signForContract(h, chainId) };
  }
}

async function resolve(addr) {
  if (typeof addr === "string") return getAddress(addr);
  if (typeof addr?.getAddress === "function") return getAddress(await addr.getAddress());
  return getAddress(String(addr));
}

export { toBeHex };
