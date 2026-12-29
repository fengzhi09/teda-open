package builtins

import "teda/internal/resource"

const InteractiveQuotePackage = "presales-quote-page"

const interactiveQuotePage = `{"version":1,"title":"单店商品报价","read":"presales.quote"}`

func InteractiveQuoteDigest() string {
	return sha256Hex([]byte(interactiveQuotePage))
}

// InteractiveQuoteBinding captures the immutable built-in package and page digests.
func InteractiveQuoteBinding() (resource.InteractivePageBinding, error) {
	pkg, err := interactiveQuotePackage()
	if err != nil {
		return resource.InteractivePageBinding{}, err
	}
	digest, err := resource.PackageDigest(pkg.FS)
	if err != nil {
		return resource.InteractivePageBinding{}, err
	}
	return resource.InteractivePageBinding{
		Source: SourceBuiltin, PackageID: pkg.PackageID, Revision: pkg.Revision,
		SHA256: digest, PageSHA256: InteractiveQuoteDigest(),
	}, nil
}

func interactiveQuotePackage() (builtinPackage, error) {
	const page = "quote.json"
	manifest := resource.Manifest{
		ID: InteractiveQuotePackage, Revision: 1, Title: "单店商品报价",
		Page: page,
	}
	fsys, err := assemblePackageFS(manifest, map[string][]byte{page: []byte(interactiveQuotePage)})
	return builtinPackage{PackageID: manifest.ID, Revision: manifest.Revision, FS: fsys}, err
}
