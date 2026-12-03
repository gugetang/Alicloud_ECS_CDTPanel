package api

import _ "embed"

// defaultLogoSVG is the project's own logo (repo logo/cdt-logo.svg:
// purple "Ali" wordmark + server icon, animated flow effect), embedded
// into the binary so a fresh deployment shows a logo without an
// upload — the same fallback Python had (app/api.py DEFAULT_LOGO,
// _display_logo_path falling back to the repo logo).
//
// go:embed cannot reach outside the package directory, so the file
// under assets/ is a verbatim copy of the canonical logo/cdt-logo.svg;
// TestDefaultLogoMatchesRepoLogo fails if the two ever drift apart.
// The canonical file stays at logo/cdt-logo.svg.
var (
	//go:embed assets/default-logo.svg
	defaultLogoSVG []byte
)
