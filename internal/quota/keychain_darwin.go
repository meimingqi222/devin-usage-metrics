//go:build darwin

package quota

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

const macCFStringEncodingUTF8 = 0x08000100

var (
	macCFStringCreate          func(alloc uintptr, text string, encoding uint32) uintptr
	macCFDataCreate            func(alloc uintptr, bytes *byte, length int) uintptr
	macCFDictionaryCreate      func(alloc uintptr, capacity int, keyCallbacks, valueCallbacks uintptr) uintptr
	macCFDictionarySetValue    func(dictionary, key, value uintptr)
	macCFRelease               func(cf uintptr)
	macCFDataGetLength         func(data uintptr) int
	macCFDataGetBytePtr        func(data uintptr) *byte
	macSecItemAdd              func(attributes uintptr, result *uintptr) int32
	macSecItemUpdate           func(query, attributes uintptr) int32
	macSecItemCopyMatching     func(query uintptr, result *uintptr) int32
	macSecItemDelete           func(query uintptr) int32
	macSecClass                uintptr
	macSecClassGenericPassword uintptr
	macSecAttrService          uintptr
	macSecAttrAccount          uintptr
	macSecValueData            uintptr
	macSecReturnData           uintptr
	macSecMatchLimit           uintptr
	macSecMatchLimitOne        uintptr
	macCFBooleanTrue           uintptr
	macCFDictionaryKeyCB       uintptr
	macCFDictionaryValueCB     uintptr

	macKeychainLoadOnce sync.Once
	macKeychainLoadErr  error
)

func loadMacKeychain() error {
	macKeychainLoadOnce.Do(func() {
		cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			macKeychainLoadErr = err
			return
		}
		security, err := purego.Dlopen("/System/Library/Frameworks/Security.framework/Security", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			macKeychainLoadErr = err
			return
		}
		bind := func(target any, handle uintptr, name string) bool {
			sym, err := purego.Dlsym(handle, name)
			if err != nil || sym == 0 {
				macKeychainLoadErr = fmt.Errorf("missing macOS framework symbol %s", name)
				return false
			}
			purego.RegisterFunc(target, sym)
			return true
		}
		constant := func(handle uintptr, name string) uintptr {
			sym, err := purego.Dlsym(handle, name)
			if err != nil || sym == 0 {
				macKeychainLoadErr = fmt.Errorf("missing macOS framework constant %s", name)
				return 0
			}
			return macKeychainSymbolValue(sym)
		}
		address := func(handle uintptr, name string) uintptr {
			sym, err := purego.Dlsym(handle, name)
			if err != nil || sym == 0 {
				macKeychainLoadErr = fmt.Errorf("missing macOS framework callbacks %s", name)
				return 0
			}
			return sym
		}
		bind(&macCFStringCreate, cf, "CFStringCreateWithCString")
		bind(&macCFDataCreate, cf, "CFDataCreate")
		bind(&macCFDictionaryCreate, cf, "CFDictionaryCreateMutable")
		bind(&macCFDictionarySetValue, cf, "CFDictionarySetValue")
		bind(&macCFRelease, cf, "CFRelease")
		bind(&macCFDataGetLength, cf, "CFDataGetLength")
		bind(&macCFDataGetBytePtr, cf, "CFDataGetBytePtr")
		bind(&macSecItemAdd, security, "SecItemAdd")
		bind(&macSecItemUpdate, security, "SecItemUpdate")
		bind(&macSecItemCopyMatching, security, "SecItemCopyMatching")
		bind(&macSecItemDelete, security, "SecItemDelete")
		macCFBooleanTrue = constant(cf, "kCFBooleanTrue")
		macCFDictionaryKeyCB = address(cf, "kCFTypeDictionaryKeyCallBacks")
		macCFDictionaryValueCB = address(cf, "kCFTypeDictionaryValueCallBacks")
		macSecClass = constant(security, "kSecClass")
		macSecClassGenericPassword = constant(security, "kSecClassGenericPassword")
		macSecAttrService = constant(security, "kSecAttrService")
		macSecAttrAccount = constant(security, "kSecAttrAccount")
		macSecValueData = constant(security, "kSecValueData")
		macSecReturnData = constant(security, "kSecReturnData")
		macSecMatchLimit = constant(security, "kSecMatchLimit")
		macSecMatchLimitOne = constant(security, "kSecMatchLimitOne")
	})
	return macKeychainLoadErr
}

// macKeychainSymbolValue reads the pointer-sized value held by an exported
// CoreFoundation constant symbol. The extra dereference avoids converting the
// symbol address itself from uintptr to unsafe.Pointer.
func macKeychainSymbolValue(address uintptr) uintptr {
	return **(**uintptr)(unsafe.Pointer(&address))
}

func macKeychainRelease(ref uintptr) {
	if ref != 0 {
		macCFRelease(ref)
	}
}

func macKeychainString(text string) uintptr {
	return macCFStringCreate(0, text, macCFStringEncodingUTF8)
}

func macKeychainDictionary() uintptr {
	return macCFDictionaryCreate(0, 0, macCFDictionaryKeyCB, macCFDictionaryValueCB)
}

func macKeychainBaseQuery(service, account uintptr) uintptr {
	query := macKeychainDictionary()
	macCFDictionarySetValue(query, macSecClass, macSecClassGenericPassword)
	macCFDictionarySetValue(query, macSecAttrService, service)
	macCFDictionarySetValue(query, macSecAttrAccount, account)
	return query
}

func macKeychainData(data []byte) uintptr {
	if len(data) == 0 {
		return 0
	}
	return macCFDataCreate(0, &data[0], len(data))
}

// writeMacKeychainSecret updates an existing generic-password item in process.
// It deliberately does not create missing items: a newly created item would
// trust this application rather than Codex, so auto mode keeps file-backed
// logins instead of performing a migration Codex cannot read.
func writeMacKeychainSecret(service, account, text string) error {
	if service == "" || account == "" || text == "" || strings.ContainsRune(service, 0) || strings.ContainsRune(account, 0) {
		return errors.New("keychain item is incomplete")
	}
	if err := loadMacKeychain(); err != nil {
		return err
	}
	serviceRef := macKeychainString(service)
	accountRef := macKeychainString(account)
	if serviceRef == 0 || accountRef == 0 {
		return errors.New("keychain strings unavailable")
	}
	defer macKeychainRelease(serviceRef)
	defer macKeychainRelease(accountRef)
	secretBytes := []byte(text)
	secret := macKeychainData(secretBytes)
	if secret == 0 {
		return errors.New("keychain data unavailable")
	}
	defer macKeychainRelease(secret)
	query := macKeychainBaseQuery(serviceRef, accountRef)
	attributes := macKeychainDictionary()
	if query == 0 || attributes == 0 {
		return errors.New("keychain query unavailable")
	}
	defer macKeychainRelease(query)
	defer macKeychainRelease(attributes)
	macCFDictionarySetValue(attributes, macSecValueData, secret)
	status := macSecItemUpdate(query, attributes)
	runtime.KeepAlive(secretBytes)
	if status != 0 {
		return fmt.Errorf("keychain update status %d", status)
	}
	return nil
}
