//go:build openssl

// Package osslref binds OpenSSL (>= 3.5, which ships FIPS 205 SLH-DSA) as an
// independent reference implementation. It is used to cross-check the pure-Go
// CIRCL implementation and as a faster fallback signer.
//
// Build/test with:  go test -tags openssl ./crypto/pq/osslref/
package osslref

/*
#cgo LDFLAGS: -lcrypto
#include <stdlib.h>
#include <string.h>
#include <openssl/evp.h>
#include <openssl/params.h>
#include <openssl/err.h>
#include <openssl/crypto.h>
#include <stdio.h>

// OpenSSL rejects a NULL octet-string param; use a real pointer for empty contexts.
static const unsigned char pq_empty[1] = {0};
#define PQ_CTX(p) ((p) == NULL ? pq_empty : (p))

static int pq_sign(const char *alg, const unsigned char *sk, size_t sklen,
                   const unsigned char *ctxs, size_t ctxlen, int deterministic,
                   const unsigned char *msg, size_t msglen,
                   unsigned char *sig, size_t *siglen) {
    int ok = 0;
    EVP_PKEY *pkey = EVP_PKEY_new_raw_private_key_ex(NULL, alg, NULL, sk, sklen);
    EVP_MD_CTX *mctx = EVP_MD_CTX_new();
    OSSL_PARAM params[3];
    params[0] = OSSL_PARAM_construct_octet_string("context-string", (void*)PQ_CTX(ctxs), ctxlen);
    params[1] = OSSL_PARAM_construct_int("deterministic", &deterministic);
    params[2] = OSSL_PARAM_construct_end();
    if (pkey == NULL || mctx == NULL) goto done;
    if (EVP_DigestSignInit_ex(mctx, NULL, NULL, NULL, NULL, pkey, params) != 1) goto done;
    if (EVP_DigestSign(mctx, sig, siglen, msg, msglen) != 1) goto done;
    ok = 1;
done:
    EVP_MD_CTX_free(mctx);
    EVP_PKEY_free(pkey);
    return ok;
}

static int pq_verify(const char *alg, const unsigned char *pk, size_t pklen,
                     const unsigned char *ctxs, size_t ctxlen,
                     const unsigned char *msg, size_t msglen,
                     const unsigned char *sig, size_t siglen) {
    int ok = 0;
    EVP_PKEY *pkey = EVP_PKEY_new_raw_public_key_ex(NULL, alg, NULL, pk, pklen);
    EVP_MD_CTX *mctx = EVP_MD_CTX_new();
    OSSL_PARAM params[2];
    params[0] = OSSL_PARAM_construct_octet_string("context-string", (void*)PQ_CTX(ctxs), ctxlen);
    params[1] = OSSL_PARAM_construct_end();
    if (pkey == NULL || mctx == NULL) goto done;
    if (EVP_DigestVerifyInit_ex(mctx, NULL, NULL, NULL, NULL, pkey, params) != 1) goto done;
    ok = EVP_DigestVerify(mctx, sig, siglen, msg, msglen) == 1;
done:
    if (!ok && getenv("PQ_OSSL_DEBUG")) ERR_print_errors_fp(stderr);
    EVP_MD_CTX_free(mctx);
    EVP_PKEY_free(pkey);
    ERR_clear_error();
    return ok;
}

static const char *pq_version(void) { return OpenSSL_version(OPENSSL_VERSION); }
*/
import "C"

import (
	"errors"
	"unsafe"

	"github.com/wanchain/pure-pq-chain/crypto/pq"
)

// Version returns the runtime OpenSSL version string.
func Version() string { return C.GoString(C.pq_version()) }

func bytesPtr(b []byte) *C.uchar {
	if len(b) == 0 {
		return nil
	}
	return (*C.uchar)(unsafe.Pointer(&b[0]))
}

// Sign signs msg with the raw FIPS 205 private key sk.
func Sign(alg pq.Alg, sk []byte, domain string, msg []byte, deterministic bool) ([]byte, error) {
	name := C.CString(alg.String())
	defer C.free(unsafe.Pointer(name))
	sig := make([]byte, alg.SignatureSize())
	siglen := C.size_t(len(sig))
	det := C.int(0)
	if deterministic {
		det = 1
	}
	ctx := []byte(domain)
	if C.pq_sign(name, bytesPtr(sk), C.size_t(len(sk)), bytesPtr(ctx), C.size_t(len(ctx)), det,
		bytesPtr(msg), C.size_t(len(msg)), bytesPtr(sig), &siglen) != 1 {
		return nil, errors.New("osslref: sign failed (OpenSSL >= 3.5 required)")
	}
	return sig[:siglen], nil
}

// Verify verifies sig with OpenSSL.
func Verify(pub pq.PublicKey, domain string, msg, sig []byte) bool {
	name := C.CString(pub.Alg.String())
	defer C.free(unsafe.Pointer(name))
	ctx := []byte(domain)
	return C.pq_verify(name, bytesPtr(pub.Bytes), C.size_t(len(pub.Bytes)), bytesPtr(ctx), C.size_t(len(ctx)),
		bytesPtr(msg), C.size_t(len(msg)), bytesPtr(sig), C.size_t(len(sig))) == 1
}
