package main

import (
	"crypto/sha256"
	"errors"
	"net"
	"net/http"
	"os"
)

const paperAPIPath = "/v1/paper/"

type paperAccess struct {
	local    bool
	hasToken bool
	expected [sha256.Size]byte
}

func paperAccessFrom(address, internalToken string, production, allowLocal bool, research researchAccess) (paperAccess, error) {
	if allowLocal && (production || !numericLoopback(address)) {
		return paperAccess{}, errors.New("unauthenticated local development requires a numeric loopback listener outside production")
	}
	token, err := readCredential(os.Getenv, "TRADINGBOT_PAPER_API_TOKEN")
	if err != nil {
		return paperAccess{}, err
	}
	if token == "" {
		return paperAccess{local: allowLocal}, nil
	}
	if allowLocal {
		return paperAccess{}, errors.New("configure either a paper API token or unauthenticated local development")
	}
	if !researchTokenPattern.MatchString(token) {
		return paperAccess{}, errors.New("paper API token must contain 64 lowercase hexadecimal characters")
	}
	expected := sha256.Sum256([]byte("Bearer " + token))
	if token == internalToken || (research.enabled && (expected == research.scheduler || expected == research.worker)) {
		return paperAccess{}, errors.New("paper API token must be distinct from the internal and research credentials")
	}
	return paperAccess{hasToken: true, expected: expected}, nil
}

func numericLoopback(address string) bool {
	host, _, err := net.SplitHostPort(address)
	return err == nil && net.ParseIP(host).IsLoopback()
}

func (access paperAccess) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (access.local && numericLoopback(r.RemoteAddr)) || (access.hasToken && authorized(r, access.expected)) {
			next.ServeHTTP(w, r)
			return
		}
		rejectCredential(w, "invalid paper API credentials")
	})
}
