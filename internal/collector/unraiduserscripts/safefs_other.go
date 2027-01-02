//go:build !linux

package unraiduserscripts

import (
	"errors"
	"os"
)

// The plugin only exists on Unraid, which is Linux. Elsewhere every read
// fails, so the collector reports a read failure and publishes nothing; it
// never registers anyway, because jobs.unraid_user_scripts needs Unraid.

func (w walker) openDir(...string) (*os.File, error) { return nil, errors.ErrUnsupported }

func statIn(*os.File, string) (fileSig, error) { return fileSig{}, errors.ErrUnsupported }

func entryIsDir(*os.File, string) (bool, error) { return false, errors.ErrUnsupported }

func openFileIn(*os.File, string) (*os.File, fileSig, error) {
	return nil, fileSig{}, errors.ErrUnsupported
}

func (w walker) openDirAt(*os.File, string) (*os.File, error) { return nil, errors.ErrUnsupported }
