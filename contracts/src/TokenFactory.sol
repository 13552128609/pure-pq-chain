// SPDX-License-Identifier: MIT
pragma solidity ^0.8.24;

import "./PQToken.sol";

/// @title TokenFactory - issue a new ERC-20 without writing Solidity.
contract TokenFactory {
    address[] public tokens;

    event TokenCreated(address indexed token, address indexed owner, string name, string symbol, uint256 supply);

    function createToken(string calldata name, string calldata symbol, uint256 supply) external returns (address) {
        PQToken t = new PQToken(name, symbol, supply, msg.sender);
        tokens.push(address(t));
        emit TokenCreated(address(t), msg.sender, name, symbol, supply);
        return address(t);
    }

    function tokenCount() external view returns (uint256) {
        return tokens.length;
    }
}
