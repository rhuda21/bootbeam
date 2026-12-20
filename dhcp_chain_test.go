package main

import "testing"

func TestChainStockIPXE(t *testing.T) {
	mac := "aa:bb:cc:00:00:01"
	a, b := []byte{1, 2, 3, 4}, []byte{9, 9, 9, 9}
	if !chainStockIPXE(mac, a) {
		t.Fatal("first request should chain the loader")
	}
	if !chainStockIPXE(mac, a) {
		t.Fatal("ack of the same exchange should get the same answer")
	}
	if chainStockIPXE(mac, b) {
		t.Fatal("the loader asking again must go on to the menu")
	}
	if chainStockIPXE(mac, b) {
		t.Fatal("same exchange keeps its answer")
	}
}
