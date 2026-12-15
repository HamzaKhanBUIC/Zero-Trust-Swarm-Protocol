// Command registry runs the zero-trust secure swarm registry service.
// It connects to the local IdP daemon to bootstrap its own mTLS certificate,
// then listens for secure mTLS connections from agents to handle swarm discovery.
package main

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/HamzaKhanBUIC/Zero-Trust-Swarm-Protocol/pkg/idp"
	"github.com/HamzaKhanBUIC/Zero-Trust-Swarm-Protocol/pkg/policy"
	"github.com/HamzaKhanBUIC/Zero-Trust-Swarm-Protocol/pkg/protocol"
	"github.com/HamzaKhanBUIC/Zero-Trust-Swarm-Protocol/pkg/registry"
	"github.com/HamzaKhanBUIC/Zero-Trust-Swarm-Protocol/pkg/transport"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:9000", "Registry service listen address")
	flag.Parse()

	fmt.Println("╔══════════════════════════════════════════════╗")
	fmt.Println("║   Zero-Trust Swarm Secure Discovery Registry ║")
	fmt.Println("╚══════════════════════════════════════════════╝")
	fmt.Println()

	// 1. Fetch registry's own credential dynamically from the local Workload Identity API
	fmt.Println("🔑 Bootstrapping registry credential from IdP...")
	resp, err := idp.FetchIdentity(registry.ServiceID)
	if err != nil {
		log.Fatalf("Bootstrapping failed: %v", err)
	}
	fmt.Println("  ✓ Dynamic in-memory credential retrieved.")

	// 2. Build custom transport configuration from retrieved credentials
	cert, err := tls.X509KeyPair([]byte(resp.CertPEM), []byte(resp.KeyPEM))
	if err != nil {
		log.Fatalf("Failed to parse X509 keypair: %v", err)
	}

	// Parse private key for payload signing
	privKeyAny := cert.PrivateKey
	_, ok := privKeyAny.(crypto.PrivateKey)
	ecdsaPrivKey, ok := privKeyAny.(*ecdsa.PrivateKey)
	if !ok {
		log.Fatalf("❌ Private key is not ECDSA")
	}

	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM([]byte(resp.CAPEM)) {
		log.Fatalf("Failed to parse CA cert from IdP")
	}

	swarmTLS := &transport.SwarmTLS{
		AgentID:    registry.ServiceID,
		TLSConfig:  transport.NewTLSConfig(cert, caPool),
		CACertPool: caPool,
	}

	// Initialize Policy Engine for Registry
	fmt.Println("🛡️  Initializing Zero-Trust Policy Engine for Registry...")
	policyEngine := policy.NewEngine([]policy.Rule{
		{
			Effect:     policy.Allow,
			Principals: []string{"spiffe://swarm.local/agent/*"},
			Actions:    []protocol.MessageType{protocol.TypeRegister, protocol.TypeQuery},
		},
	})

	// 3. Start Swarm Registry service
	reg := registry.NewSwarmRegistry()

	// Start Dashboard UI Server
	dashServer := registry.NewServer(reg)
	go dashServer.Start("127.0.0.1:3000")

	ln, err := swarmTLS.Listen(*listen)
	if err != nil {
		log.Fatalf("Failed to listen on %s: %v", *listen, err)
	}
	defer ln.Close()
	fmt.Printf("👂 Discovery Registry secure server listening on %s (mTLS strictly enforced)\n\n", *listen)

	// Graceful shutdown
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		fmt.Println("\n🛑 Shutting down Registry...")
		ln.Close()
		os.Exit(0)
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			break
		}
		go handleRegistryClient(conn, swarmTLS, reg, dashServer, ecdsaPrivKey, policyEngine)
	}
}

func handleRegistryClient(conn net.Conn, swarmTLS *transport.SwarmTLS, reg *registry.SwarmRegistry, dashServer *registry.Server, privKey *ecdsa.PrivateKey, engine *policy.Engine) {
	defer conn.Close()
	tlsConn := conn.(*tls.Conn)

	if err := tlsConn.Handshake(); err != nil {
		log.Printf("❌ Handshake failed: %v", err)
		return
	}

	peerID := transport.ExtractPeerID(tlsConn)

	// Read message
	msg, err := protocol.ReadMessage(conn)
	if err != nil {
		log.Printf("Read error from peer %s: %v", peerID, err)
		return
	}

	// Cryptographic Integrity Check (fails closed)
	if err := transport.VerifyPeerSignature(tlsConn.ConnectionState(), msg); err != nil {
		log.Printf("❌ [INTEGRITY FAILURE] Payload signature invalid from %s: %v", peerID, err)
		return
	}

	// Zero-Trust Policy Check
	if !engine.Evaluate(peerID, msg.Type) {
		log.Printf("⛔ [POLICY DENY] Action %s denied for principal %s", msg.Type, peerID)
		dashServer.BroadcastEvent("deny", peerID, fmt.Sprintf("Policy denied action %s", msg.Type))
		reply := protocol.NewMessage(protocol.TypeResult, "swarm-registry", peerID, "⛔ POLICY DENY: Unauthorized")
		reply.Sign(privKey)
		protocol.WriteMessage(conn, reply)
		return
	}

	switch msg.Type {
	case protocol.TypeRegister:
		// Message payload contains Capability/Address config for the caller itself
		rec, err := boundRecord(tlsConn.ConnectionState(), msg.Payload)
		if err != nil {
			log.Printf("⛔ [REGISTRATION DENIED] from %s: %v", peerID, err)
			dashServer.BroadcastEvent("deny", peerID, fmt.Sprintf("Registration denied: %v", err))
			reply := protocol.NewMessage(protocol.TypeResult, registry.ServiceID, peerID, "⛔ REGISTRATION DENIED: identity mismatch")
			if err := reply.Sign(privKey); err == nil {
				_ = protocol.WriteMessage(conn, reply)
			}
			return
		}
		reg.Register(rec.AgentID, rec.Address, rec.Capabilities)
		log.Printf("📝 Registered Agent: %s, Address: %s, Capabilities: %v", rec.AgentID, rec.Address, rec.Capabilities)
		dashServer.BroadcastEvent("register", rec.AgentID, fmt.Sprintf("Registered capabilities: %v", rec.Capabilities))

		reply := protocol.NewMessage(protocol.TypeResult, "swarm-registry", peerID, "SUCCESS")
		reply.Sign(privKey)
		_ = protocol.WriteMessage(conn, reply)

	case protocol.TypeQuery:
		// Message payload contains requested capability (if any)
		reqCap := msg.Payload
		records := reg.Query(reqCap)

		dashServer.BroadcastEvent("query", peerID, fmt.Sprintf("Queried capability: %s", reqCap))

		respBytes, _ := json.Marshal(registry.QueryResponse{Agents: records})
		reply := protocol.NewMessage(protocol.TypeResult, "swarm-registry", peerID, string(respBytes))
		reply.Sign(privKey)
		_ = protocol.WriteMessage(conn, reply)
		log.Printf("🔍 Queried for capability %q -> returned %d records to %s", reqCap, len(records), peerID)
	}
}

// boundRecord parses a registration and rejects it unless it is for the
// agent whose certificate authenticated the connection. The agent ID in the
// payload is never trusted on its own.
func boundRecord(state tls.ConnectionState, payload string) (registry.AgentRecord, error) {
	var rec registry.AgentRecord
	if err := json.Unmarshal([]byte(payload), &rec); err != nil {
		return rec, fmt.Errorf("parse registration: %w", err)
	}
	if err := transport.VerifyPeerID(state, rec.AgentID); err != nil {
		return rec, fmt.Errorf("registration for %q: %w", rec.AgentID, err)
	}
	return rec, nil
}
