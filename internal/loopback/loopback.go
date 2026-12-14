// Package loopback lets Android's web view reach the app's own server on
// 127.0.0.1, which the player and its video come from. Android refuses
// unencrypted HTTP unless the app's manifest names the hosts it is for,
// which this module's manifest does. Importing the package is enough; on
// other systems it does nothing.
package loopback

// Loopback is what the module answers to.
//
//mygo:native
type Loopback interface {
	// Permitted reports whether the system lets the app reach 127.0.0.1
	// over HTTP.
	Permitted() (bool, error)
}
