package hex

import (
	"encoding/base64"
	"strings"
)

// hexpmRootKeysBase64 are the root public keys of hex.pm
// (https://hex.pm/docs/public_keys), as hex_core v0.22.0 compiles them in:
// DER-encoded SubjectPublicKeyInfo, P-384.
var hexpmRootKeysBase64 = []string{
	"MHYwEAYHKoZIzj0CAQYFK4EEACIDYgAEnlCjUIrDO5cr8pFCWnWKpCRZisCheOTn" +
		"t62BsIIsE5TOoP9jcwJ1wmGOEaXN28gbhamkBoItm0APbxkRbcdgTxZdtbFkvOAF" +
		"/vq9dmxjPja7cz64AVjQn0dXuObgIMLi",
	"MHYwEAYHKoZIzj0CAQYFK4EEACIDYgAE4dKUMP5hteBmf4XrZi8ELqDiLkO38ww5" +
		"UOPoig+LvpHBXnDgVG7fOMWmgP7FFJaV7dOxCYdEGrVRhZYybVpZCfhUzpfIcJPs" +
		"cZ1e9DG67fltCDpSzUU1PPx5+5bI9cf3",
	"MHYwEAYHKoZIzj0CAQYFK4EEACIDYgAE+J4+nS1KQoGW2+Y7/ZaHpqbKPAfHZNp2" +
		"FXg7GTEzrvGgP7eo0NM9MEv5yxD2IsAPw9Rtz+URpS2GZcXMg6ETIr01MfZkTX4j" +
		"CbRfoN0A1dYcYoroPyj4rIi/PV2+2HxW",
}

func hexpmRootKeys() []Key {
	keys := make([]Key, 0, len(hexpmRootKeysBase64))
	for _, b64 := range hexpmRootKeysBase64 {
		der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
		if err != nil {
			panic("hex: bad hex.pm root key: " + err.Error())
		}
		algorithm, _, err := ParsePublicKey(der)
		if err != nil {
			panic("hex: bad hex.pm root key: " + err.Error())
		}
		keys = append(keys, Key{Algorithm: algorithm, PublicKey: der, Status: KeyActive})
	}
	return keys
}
