package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"toyengine/internal/store"
)

// ENGINE_STORE picks the backend
func storeKind() (string, error) {
	if k := os.Getenv("ENGINE_STORE"); k != "" {
		return k, nil
	}
	return "", errors.New("ENGINE_STORE is unset or empty: set it to localdir or s3 (a hook only sees it if Apache passes it on, see PassEnv in git-http.conf)")
}

// the one bucket for s3. provisioning creates it, S3Store never does
const s3Bucket = "toyengine"

// openStore builds the store of one repo. localdir creates its directories, so only writers
// should call this. s3 creates nothing and makes no request here.
func openStore(repo string) (store.Store, error) {
	kind, err := storeKind()
	if err != nil {
		return nil, err
	}
	switch kind {
	case "localdir":
		st, err := store.NewLocalDirStore(filepath.Join(dataDir(), "store", repo))
		if err != nil {
			return nil, err // not "return st, err", that is a typed nil inside the interface
		}
		return st, nil
	case "s3":
		st, err := s3Store(repo)
		if err != nil {
			return nil, err
		}
		return st, nil
	default:
		return nil, unknownKind(kind)
	}
}

func unknownKind(kind string) error {
	return fmt.Errorf("unknown ENGINE_STORE %q (supported: localdir, s3)", kind)
}

// s3Store builds the S3 backend from the environment. It makes no request.
func s3Store(repo string) (*store.S3Store, error) {
	endpoint := os.Getenv("ENGINE_S3_ENDPOINT")
	if endpoint == "" {
		return nil, errors.New("ENGINE_STORE=s3 needs ENGINE_S3_ENDPOINT (e.g. http://localhost:8333)")
	}
	return store.NewS3Store(endpoint, s3Bucket, repo), nil
}

// openStoreReadOnly is for inspect and replay. It must not create anything (hooks run as
// www-data, dirs made by the admin would be root owned), so a repo with no log is an error.
func openStoreReadOnly(repo string) (store.Store, error) {
	kind, err := storeKind()
	if err != nil {
		return nil, err
	}
	if kind == "localdir" {
		root := filepath.Join(dataDir(), "store", repo)
		if _, err := os.Stat(filepath.Join(root, "log")); err != nil {
			return nil, fmt.Errorf("no log for repo %q under %s (nothing pushed yet, or wrong name)", repo, root)
		}
	}
	return openStore(repo)
}

// runInitStore is for start.sh and provisions the backend: s3 gets its bucket, localdir needs nothing.
// It creates no local files, because start.sh runs it as root.
func runInitStore() int {
	kind, err := storeKind()
	if err != nil {
		fmt.Fprintln(os.Stderr, "toyengine:", err)
		return 1
	}
	switch kind {
	case "localdir":
		fmt.Println("init-store: localdir needs no setup")
	case "s3":
		st, err := s3Store("")
		if err == nil {
			err = st.EnsureBucket()
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "toyengine: init-store:", err)
			return 1
		}
		fmt.Printf("init-store: bucket %q is ready at %s\n", s3Bucket, os.Getenv("ENGINE_S3_ENDPOINT"))
	default:
		fmt.Fprintln(os.Stderr, "toyengine:", unknownKind(kind))
		return 1
	}
	return 0
}
