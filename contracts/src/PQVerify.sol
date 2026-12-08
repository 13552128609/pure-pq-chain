// SPDX-License-Identifier: MIT
pragma solidity ^0.8.24;

/// @title PQVerify - SLH-DSA signature verification for contracts.
/// @notice Wraps the PQ-Chain precompile at 0x...0901 (the post-quantum
///         replacement for ecrecover). Signatures must be made with the FIPS 205
///         context string "PQCHAIN/EVM/v1/<chainId>" (e.g. "PQCHAIN/EVM/v1/8888" on mainnet),
///         so a signature made for one network never verifies on another.
library PQVerify {
    address internal constant PRECOMPILE = address(0x0901);
    uint8 internal constant SLH_DSA_SHAKE_128S = 1;
    uint8 internal constant SLH_DSA_SHAKE_128F = 2;

    function verify(uint8 alg, bytes32 message, bytes memory publicKey, bytes memory signature)
        internal view returns (bool)
    {
        (bool ok, bytes memory out) =
            PRECOMPILE.staticcall(abi.encodePacked(alg, message, publicKey, signature));
        return ok && out.length == 32 && uint256(bytes32(out)) == 1;
    }
}

/// @notice Demo / test contract: a post-quantum signed "check" that anyone can
///         submit, plus a probe showing ecrecover is disabled.
contract PQVerifyDemo {
    event Verified(bytes32 indexed message, bool valid);

    function check(uint8 alg, bytes32 message, bytes calldata publicKey, bytes calldata signature)
        external view returns (bool)
    {
        return PQVerify.verify(alg, message, publicKey, signature);
    }

    function checkAndLog(uint8 alg, bytes32 message, bytes calldata publicKey, bytes calldata signature)
        external returns (bool valid)
    {
        valid = PQVerify.verify(alg, message, publicKey, signature);
        emit Verified(message, valid);
    }

    /// Always address(0) on PQ-Chain: the secp256k1 precompile is removed.
    function ecrecoverProbe(bytes32 h, uint8 v, bytes32 r, bytes32 s) external pure returns (address) {
        return ecrecover(h, v, r, s);
    }
}
