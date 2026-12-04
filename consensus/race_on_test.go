//go:build race

package consensus

// SLH-DSA is ~25x slower under the race detector (128f sign ~1.7s), so
// liveness tests stretch their timeouts and deadlines instead of skipping.
const timeScale = 25
