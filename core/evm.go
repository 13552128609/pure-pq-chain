package core

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	gcore "github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/wanchain/pure-pq-chain/core/types"
	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// EVMChainConfig is the go-ethereum fork configuration we execute under:
// everything up to Cancun is active from genesis; later forks (Prague's
// EIP-7702 delegations etc.) are deliberately not enabled.
func EVMChainConfig(chainID *big.Int) *params.ChainConfig {
	zero := uint64(0)
	return &params.ChainConfig{
		ChainID:                 new(big.Int).Set(chainID),
		HomesteadBlock:          big.NewInt(0),
		EIP150Block:             big.NewInt(0),
		EIP155Block:             big.NewInt(0),
		EIP158Block:             big.NewInt(0),
		ByzantiumBlock:          big.NewInt(0),
		ConstantinopleBlock:     big.NewInt(0),
		PetersburgBlock:         big.NewInt(0),
		IstanbulBlock:           big.NewInt(0),
		MuirGlacierBlock:        big.NewInt(0),
		BerlinBlock:             big.NewInt(0),
		LondonBlock:             big.NewInt(0),
		ArrowGlacierBlock:       big.NewInt(0),
		GrayGlacierBlock:        big.NewInt(0),
		MergeNetsplitBlock:      big.NewInt(0),
		TerminalTotalDifficulty: big.NewInt(0),
		ShanghaiTime:            &zero,
		CancunTime:              &zero,
		BlobScheduleConfig:      &params.BlobScheduleConfig{Cancun: params.DefaultCancunBlobConfig},
	}
}

// SLHDSAVerifyAddress is the precompile that lets contracts verify SLH-DSA
// signatures (the post-quantum replacement for ecrecover).
var SLHDSAVerifyAddress = common.HexToAddress("0x0000000000000000000000000000000000000901")

// DomainEVM is the FIPS 205 context string used by the precompile, so a
// signature made for a contract can never be replayed as a transaction or
// block signature (and vice versa).
const DomainEVM = "PQCHAIN/EVM/v1"

// EVMDomain is the context string the precompile verifies under on a given
// chain: DomainEVM + "/" + chain id. A signature made for a contract on one
// network (devnet 7777, testnet 9999, mainnet 8888) therefore never verifies
// on another, even if the contract does not hash the chain id into the
// message itself.
func EVMDomain(chainID *big.Int) string { return DomainEVM + "/" + chainID.String() }

// slhdsaVerify implements the precompile.
//
// Input:  alg (1 byte) || message (32 bytes) || public key || signature
// Output: 32-byte word, 1 if the signature is valid, 0 otherwise.
type slhdsaVerify struct{ domain string }

func (slhdsaVerify) Name() string { return "SLHDSA_VERIFY" }

func (slhdsaVerify) RequiredGas(input []byte) uint64 {
	if len(input) > 0 && pq.Alg(input[0]) == pq.AlgSLHDSASHAKE128f {
		return 100_000 // ~3.8 ms verify
	}
	return 40_000 // 128s: ~1.4 ms verify (ecrecover: 3000 gas for ~0.05 ms)
}

func (c slhdsaVerify) Run(input []byte) ([]byte, error) {
	out := make([]byte, 32)
	if len(input) < 33 {
		return out, nil
	}
	alg := pq.Alg(input[0])
	if !alg.Valid() || len(input) != 33+alg.PublicKeySize()+alg.SignatureSize() {
		return out, nil
	}
	msg := input[1:33]
	pub := pq.PublicKey{Alg: alg, Bytes: input[33 : 33+alg.PublicKeySize()]}
	sig := input[33+alg.PublicKeySize():]
	if pq.Verify(pub, c.domain, msg, sig) {
		out[31] = 1
	}
	return out, nil
}

// allowedPrecompiles are the Cancun precompiles kept: plain functions whose
// result does not depend on a hardness assumption. Left out on purpose,
// because what they verify is broken by a quantum computer (Shor):
//
//	0x01 ecrecover            secp256k1 ECDSA
//	0x06-0x08 bn256 add/mul/pairing   discrete log / pairings (Groth16, PLONK, BLS)
//	0x0a KZG point evaluation         pairings, trusted setup
//
// Calls to a removed address run as calls to an empty account: success,
// empty return data (Solidity's ecrecover yields address(0)).
var allowedPrecompiles = []byte{
	0x02, // sha256
	0x03, // ripemd160
	0x04, // identity
	0x05, // modexp (a function; RSA checks built on it are not PQ-safe)
	0x09, // blake2f
}

// Precompiles returns the active precompile set of a chain: the allowlist
// above plus SLH-DSA verify bound to the chain id.
func Precompiles(chainID *big.Int) vm.PrecompiledContracts {
	out := vm.PrecompiledContracts{}
	for _, b := range allowedPrecompiles {
		a := common.BytesToAddress([]byte{b})
		c, ok := vm.PrecompiledContractsCancun[a]
		if !ok {
			panic(fmt.Sprintf("precompile %s missing from go-ethereum's Cancun set", a))
		}
		out[a] = c
	}
	out[SLHDSAVerifyAddress] = slhdsaVerify{domain: EVMDomain(chainID)}
	return out
}

// newEVM builds an EVM for a block.
func newEVM(ctx *BlockContext, db vm.StateDB, h *types.Header) *vm.EVM {
	random := h.ParentHash // PREVRANDAO: deterministic, NOT a randomness source
	bctx := vm.BlockContext{
		CanTransfer: gcore.CanTransfer,
		Transfer:    gcore.Transfer,
		GetHash:     ctx.GetHash,
		Coinbase:    types.FeePoolAddress, // fees go to the pool; the proposer's cut is paid in finalizeBlock
		GasLimit:    h.GasLimit,
		BlockNumber: new(big.Int).SetUint64(h.Number),
		Time:        h.Time,
		Difficulty:  new(big.Int),
		BaseFee:     new(big.Int), // no base fee: the whole gas price goes to the proposer
		BlobBaseFee: big.NewInt(1),
		Random:      &random,
	}
	if bctx.GetHash == nil {
		bctx.GetHash = func(uint64) common.Hash { return common.Hash{} }
	}
	evm := vm.NewEVM(bctx, db, ctx.EVMConfig, vm.Config{})
	evm.SetPrecompiles(Precompiles(ctx.Cfg.ChainID))
	return evm
}
