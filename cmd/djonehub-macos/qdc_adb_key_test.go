package main

import "testing"

func TestParseQDCADBChallenge(t *testing.T) {
	challenge, err := parseQDCADBChallenge("AT+QADBKEY?\r\n+QADBKEY: 15478726\r\nOK")
	if err != nil || challenge != "15478726" {
		t.Fatalf("challenge=%q err=%v", challenge, err)
	}
	if _, err := parseQDCADBChallenge("+QADBKEY: 1234\r\nOK"); err == nil {
		t.Fatal("accepted a malformed challenge")
	}
	if _, err := parseQDCADBChallenge("+QADBKEY: 12345678\n+QADBKEY: 87654321"); err == nil {
		t.Fatal("accepted multiple challenges")
	}
}

func TestDeriveQDCADBResponse(t *testing.T) {
	response, err := deriveQDCADBResponse("15478726")
	if err != nil {
		t.Fatal(err)
	}
	if response != "n9Qq0s1x4LtgAvt" {
		t.Fatalf("response=%q", response)
	}
}
