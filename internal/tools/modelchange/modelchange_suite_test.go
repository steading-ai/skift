package main

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestModelChange(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "modelchange")
}
