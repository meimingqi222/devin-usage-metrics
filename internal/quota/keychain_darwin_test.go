//go:build darwin

package quota

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"
)

func macTestRefs(service, account string) (uintptr, uintptr) {
	return macKeychainString(service), macKeychainString(account)
}

func macTestAdd(service, account, text string) int32 {
	serviceRef, accountRef := macTestRefs(service, account)
	defer macKeychainRelease(serviceRef)
	defer macKeychainRelease(accountRef)
	data := []byte(text)
	dataRef := macKeychainData(data)
	defer macKeychainRelease(dataRef)
	attributes := macKeychainBaseQuery(serviceRef, accountRef)
	defer macKeychainRelease(attributes)
	macCFDictionarySetValue(attributes, macSecValueData, dataRef)
	status := macSecItemAdd(attributes, nil)
	runtime.KeepAlive(data)
	return status
}

func macTestRead(service, account string) ([]byte, int32) {
	serviceRef, accountRef := macTestRefs(service, account)
	defer macKeychainRelease(serviceRef)
	defer macKeychainRelease(accountRef)
	query := macKeychainBaseQuery(serviceRef, accountRef)
	defer macKeychainRelease(query)
	macCFDictionarySetValue(query, macSecReturnData, macCFBooleanTrue)
	macCFDictionarySetValue(query, macSecMatchLimit, macSecMatchLimitOne)
	var result uintptr
	status := macSecItemCopyMatching(query, &result)
	if status != 0 {
		return nil, status
	}
	defer macKeychainRelease(result)
	length := macCFDataGetLength(result)
	out := make([]byte, length)
	if length > 0 {
		copy(out, unsafe.Slice(macCFDataGetBytePtr(result), length))
	}
	return out, 0
}

func macTestDelete(service, account string) {
	serviceRef, accountRef := macTestRefs(service, account)
	defer macKeychainRelease(serviceRef)
	defer macKeychainRelease(accountRef)
	query := macKeychainBaseQuery(serviceRef, accountRef)
	defer macKeychainRelease(query)
	macSecItemDelete(query)
}

func TestMacKeychainWriteRoundTrip(t *testing.T) {
	if err := loadMacKeychain(); err != nil {
		t.Fatal(err)
	}
	service := "devin-usage-metrics.test"
	account := fmt.Sprintf("fixture-%d-%d", os.Getpid(), time.Now().UnixNano())
	macTestDelete(service, account)
	t.Cleanup(func() { macTestDelete(service, account) })

	if status := macTestAdd(service, account, "initial-fixture"); status != 0 {
		t.Fatalf("add fixture: status %d", status)
	}
	updated := strings.Repeat(`{"tokens":{"access_token":"fixture","refresh_token":"fixture"}}`, 100)
	if err := updateMacKeychainSecret(service, account, updated); err != nil {
		t.Fatal(err)
	}
	got, status := macTestRead(service, account)
	if status != 0 {
		t.Fatalf("read fixture: status %d", status)
	}
	if !bytes.Equal(got, []byte(updated)) {
		t.Fatal("native keychain write did not round-trip")
	}
	helperUpdate := updated + "-helper"
	if err := RunMacKeychainWriteHelper([]string{service, account}, strings.NewReader(helperUpdate)); err != nil {
		t.Fatal(err)
	}
	got, status = macTestRead(service, account)
	if status != 0 || string(got) != helperUpdate {
		t.Fatalf("helper write did not round-trip: status %d", status)
	}
	if err := updateMacKeychainSecret(service, account+"-absent", updated); err == nil {
		t.Fatal("missing keychain items must not be created")
	}
}
