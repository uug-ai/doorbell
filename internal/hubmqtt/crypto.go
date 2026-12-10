package hubmqtt

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"errors"
)

// Hub hides MQTT payloads with AES-256-CBC in the CryptoJS/OpenSSL format
// ("Salted__" + 8-byte salt + ciphertext, key and IV from EVP_BytesToKey
// with MD5), keyed with the account's Hub private key. Same as the Kerberos
// Agent's encryption package.

var errCiphertext = errors.New("not a CryptoJS AES ciphertext")

func evpKDF(password, salt []byte) (key, iv []byte) {
	var derived, block []byte
	for len(derived) < 48 {
		h := md5.New()
		h.Write(block)
		h.Write(password)
		h.Write(salt)
		block = h.Sum(nil)
		derived = append(derived, block...)
	}
	return derived[:32], derived[32:48]
}

func aesEncrypt(plain []byte, password string) ([]byte, error) {
	salt := make([]byte, 8)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	key, iv := evpKDF([]byte(password), salt)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	data := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(data, data)
	return append(append([]byte("Salted__"), salt...), data...), nil
}

func aesDecrypt(ct []byte, password string) ([]byte, error) {
	if len(ct) < 16+aes.BlockSize || string(ct[:8]) != "Salted__" || (len(ct)-16)%aes.BlockSize != 0 {
		return nil, errCiphertext
	}
	key, iv := evpKDF([]byte(password), ct[8:16])
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	data := append([]byte(nil), ct[16:]...)
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(data, data)
	n := len(data)
	pad := int(data[n-1])
	if pad == 0 || pad > aes.BlockSize {
		return nil, errCiphertext
	}
	for _, b := range data[n-pad:] {
		if int(b) != pad {
			return nil, errCiphertext
		}
	}
	return data[:n-pad], nil
}
