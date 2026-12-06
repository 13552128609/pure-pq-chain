// web3.js bindings for the PQ-Chain specific pq_* namespace (loaded by `pqnode attach`).
web3._extend({
	property: 'pq',
	methods: [
		new web3._extend.Method({ name: 'getCommitCert', call: 'pq_getCommitCert', params: 1, inputFormatter: [web3._extend.utils.fromDecimal] }),
	],
	properties: [
		new web3._extend.Property({ name: 'chainInfo', getter: 'pq_chainInfo' }),
		new web3._extend.Property({ name: 'validators', getter: 'pq_getValidators' }),
		new web3._extend.Property({ name: 'validatorStatus', getter: 'pq_getValidatorStatus' }),
		new web3._extend.Property({ name: 'consensusStatus', getter: 'pq_consensusStatus' }),
	],
});
var pq = web3.pq;
