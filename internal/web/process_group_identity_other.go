//go:build !linux

package web

import "syscall"

func listProcessGroupMembers(int) ([]int, error) {
	return nil, errProcessGroupIdentityUnavailable
}

func openProcessGroupMemberIdentity(int) (processGroupMemberIdentity, error) {
	return processGroupMemberIdentity{}, errProcessGroupIdentityUnavailable
}

func processGroupMemberHoldsMarker(processGroupMemberIdentity, string) bool {
	return false
}

func signalProcessGroupMember(processGroupMemberIdentity, syscall.Signal) error {
	return errProcessGroupIdentityUnavailable
}

func closeProcessGroupMemberIdentity(processGroupMemberIdentity) {}

func waitProcessGroupIdentityExit(processGroupMemberIdentity) (bool, error) {
	return false, errProcessGroupIdentityUnavailable
}
