package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
)

func main() {
	port := flag.Int("port", 8080, "Port for Razorpay webhook HTTP listener")
	secret := flag.String("secret", os.Getenv("RAZORPAY_WEBHOOK_SECRET"), "Razorpay Webhook secret")
	auditFile := flag.String("audit-log", "data/audit.jsonl", "Path to audit log")
	flag.Parse()

	http.Handle("/webhook", newWebhookHandler(*secret, *auditFile))

	if *secret == "" {
		log.Printf("⚠️  No webhook secret set: signatures are NOT checked. Use only for local testing.")
	}
	log.Printf("🚀 Razorpay Webhook Server listening on port :%d ...", *port)
	log.Printf("👉 Point Razorpay Dashboard webhook or ngrok to http://localhost:%d/webhook", *port)
	if err := http.ListenAndServe(fmt.Sprintf(":%d", *port), nil); err != nil {
		log.Fatalf("Server stopped: %v", err)
	}
}
