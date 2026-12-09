package __latency_testing

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/format"
	testutils "github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils"
	testlog "github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/log"
	"github.com/openshift/cluster-node-tuning-operator/test/e2e/performanceprofile/functests/utils/nodes"
)

// TODO get commonly used variables from one shared file that defines constants
const (
	testExecutablePath = "../../../../../build/_output/bin/latency-e2e.test"
	//tool to test
	oslat       = "oslat"
	cyclictest  = "cyclictest"
	hwlatdetect = "hwlatdetect"
	//Environment variables names
	latencyTestDelay         = "LATENCY_TEST_DELAY"
	latencyTestRuntime       = "LATENCY_TEST_RUNTIME"
	latencyTestTimeoutBuffer = "LATENCY_TEST_TIMEOUT_BUFFER"
	maximumLatency           = "MAXIMUM_LATENCY"
	oslatMaxLatency          = "OSLAT_MAXIMUM_LATENCY"
	hwlatdetecMaxLatency     = "HWLATDETECT_MAXIMUM_LATENCY"
	cyclictestMaxLatency     = "CYCLICTEST_MAXIMUM_LATENCY"
	latencyTestCpus          = "LATENCY_TEST_CPUS"
	hwlatdetectTargetAllCpus = "HWLATDETECT_TARGET_ALL_CPUS"
	//invalid values error messages
	unexpectedError = "Unexpected error"
	//incorrect values error messages
	incorrectMsgPart1                  = "the environment variable "
	incorrectMsgPart2                  = " has incorrect value"
	invalidNumber                      = " has an invalid number"
	maxInt                             = "2147483647"
	minimumCpuForOslat                 = "2"
	mustBePositiveInt                  = ".*it must be a positive integer with maximum value of " + maxInt
	mustBeNonNegativeInt               = ".*it must be a non-negative integer with maximum value of " + maxInt
	mustBeBool                         = `.*it must be either "true" or "false"`
	incorrectCpuNumber                 = incorrectMsgPart1 + latencyTestCpus + incorrectMsgPart2 + mustBePositiveInt
	invalidCpuNumber                   = incorrectMsgPart1 + latencyTestCpus + invalidNumber + mustBePositiveInt
	incorrectDelay                     = incorrectMsgPart1 + latencyTestDelay + incorrectMsgPart2 + mustBeNonNegativeInt
	invalidNumberDelay                 = incorrectMsgPart1 + latencyTestDelay + invalidNumber + mustBeNonNegativeInt
	incorrectTimeoutBuffer             = incorrectMsgPart1 + latencyTestTimeoutBuffer + incorrectMsgPart2 + mustBeNonNegativeInt
	invalidNumberTimeoutBuffer         = incorrectMsgPart1 + latencyTestTimeoutBuffer + invalidNumber + mustBeNonNegativeInt
	incorrectMaxLatency                = incorrectMsgPart1 + maximumLatency + incorrectMsgPart2 + mustBeNonNegativeInt
	invalidNumberMaxLatency            = incorrectMsgPart1 + maximumLatency + invalidNumber + mustBeNonNegativeInt
	incorrectOslatMaxLatency           = incorrectMsgPart1 + "\"" + oslatMaxLatency + "\"" + incorrectMsgPart2 + mustBeNonNegativeInt
	invalidNumberOslatMaxLatency       = incorrectMsgPart1 + "\"" + oslatMaxLatency + "\"" + invalidNumber + mustBeNonNegativeInt
	incorrectCyclictestMaxLatency      = incorrectMsgPart1 + "\"" + cyclictestMaxLatency + "\"" + incorrectMsgPart2 + mustBeNonNegativeInt
	invalidNumberCyclictestMaxLatency  = incorrectMsgPart1 + "\"" + cyclictestMaxLatency + "\"" + invalidNumber + mustBeNonNegativeInt
	incorrectHwlatdetectMaxLatency     = incorrectMsgPart1 + "\"" + hwlatdetecMaxLatency + "\"" + incorrectMsgPart2 + mustBeNonNegativeInt
	invalidNumberHwlatdetectMaxLatency = incorrectMsgPart1 + "\"" + hwlatdetecMaxLatency + "\"" + invalidNumber + mustBeNonNegativeInt
	incorrectRuntime                   = incorrectMsgPart1 + latencyTestRuntime + incorrectMsgPart2 + mustBePositiveInt
	invalidNumberRuntime               = incorrectMsgPart1 + latencyTestRuntime + invalidNumber + mustBePositiveInt
	incorrectTargetAllCpus             = incorrectMsgPart1 + hwlatdetectTargetAllCpus + incorrectMsgPart2 + mustBeBool
	//success messages regex
	success = `SUCCESS.*1 Passed.*0 Failed.*2 Skipped`
	//hwlatdetect messages regex
	hwlatdetectAllCpusMsg = `running hwlatdetect across all possible CPUs`
	hwlatdetectPodCpusMsg = `CPUs assigned to the pod:`
	//required and even cpus fail message regex
	cpusRequiredEven = `LATENCY_TEST_CPUS must be set to an even number to avoid a noisy neighbor situation`
	//failure messages regex
	latencyFail = `The maximum latency measured .* is bigger than the expected one`
	fail        = `FAIL.*0 Passed.*1 Failed.*2 Skipped`
	//hwlatdetect fail message regex
	hwlatdetectFail = `Samples exceeding threshold: [^0]`
	//skip messages regex
	skipMaxLatency      = `no maximum latency value provided, skip buckets latency check`
	skipOslatCpuNumber  = `Skip the oslat test, LATENCY_TEST_CPUS is less than the minimum CPUs amount ` + minimumCpuForOslat
	skip                = `SUCCESS.*0 Passed.*0 Failed.*3 Skipped`
	skipInsufficientCpu = `Insufficient cpu to run the test`

	//used values parameters

	// we do not care about the actual system latency because CI systems are not tuned well enough to be an example for
	// latency measuring, besides this suite only cares about testing the test executable with different values of env vars.
	untunedLatencyThreshold = "10000000" //10s
	windowSize              = "1000000"
	negativeTesting         = false
	positiveTesting         = true
	// misspelledBoolValue is an intentionally invalid boolean string used to verify that
	// HWLATDETECT_TARGET_ALL_CPUS rejects values that are not exactly "true" or "false".
	misspelledBoolValue = "flase"
)

// Struct to hold each test parameters
type latencyTest struct {
	testDelay             string
	testRuntime           string
	testTimeoutBuffer     string
	testMaxLatency        string
	oslatMaxLatency       string
	cyclictestMaxLatency  string
	hwlatdetectMaxLatency string
	targetAllCpus         string
	testCpus              string
	outputMsgs            []string
	toolToTest            string
	ginkgoTimeout         string
}

var _ = DescribeTable("Test latency measurement tools tests", func(testGroup []latencyTest, isPositiveTest bool) {
	format.MaxLength = 0
	var output []byte
	var err error
	skipInsufficientCpuRegex := regexp.MustCompile(skipInsufficientCpu)
	successRegex := regexp.MustCompile(success)
	for _, test := range testGroup {
		clearEnv()
		testDescription := setEnvAndGetDescription(test)
		By(testDescription)

		if isPositiveTest {
			// We only override ginkgo default value for positive tests
			output, err = exec.Command(testExecutablePath, "-ginkgo.v", "-ginkgo.focus", test.toolToTest, "-ginkgo.timeout", test.ginkgoTimeout).Output()
		} else {
			// default ginkgo timeout value for negative tests
			output, err = exec.Command(testExecutablePath, "-ginkgo.v", "-ginkgo.focus", test.toolToTest).Output()
		}

		if err != nil {
			//we don't log Error level here because the test might be a negative check
			testlog.Info(err.Error())
		}

		ok := skipInsufficientCpuRegex.MatchString(string(output))
		if ok {
			testlog.Info(skipInsufficientCpu)
			continue
		}

		if isPositiveTest {
			if err != nil {
				testlog.Error(err.Error())
			}
			Expect(string(output)).NotTo(MatchRegexp(unexpectedError), "Unexpected error was detected in a positive test")
			//Check runtime argument in the pod's log only if the tool is expected to be executed
			ok := successRegex.MatchString(string(output))
			if ok {
				//verify the command is executed with the expected args
				//this lists of args depend on the ones the latency tool runners adds to tool command in cnf-features-deploy.
				var passedArgs []string
				switch test.toolToTest {
				case oslat:
					passedArgs = []string{"--duration " + test.testRuntime, "--rtprio ", "--cpu-list ", "--cpu-main-thread "}
				// The default image specified in test/e2e/performanceprofile/functests/utils/images/images.go cyclic test
				case cyclictest:
					passedArgs = []string{"--duration " + test.testRuntime, "--priority 95", "--threads ", "--affinity ", "--histogram ", "--interval ", "--mlockall ", "--quiet"}
				case hwlatdetect:
					thr := test.testMaxLatency
					if test.hwlatdetectMaxLatency != "" {
						thr = test.hwlatdetectMaxLatency
					}
					passedArgs = []string{"--duration " + test.testRuntime, "--threshold " + thr, "--hardlimit " + thr, "--window " + windowSize, "--width "}
				default:
					testlog.Error("the tool to test was not set")
				}

				for _, argument := range passedArgs {
					Expect(strings.Contains(string(output), argument)).To(BeTrue(), "The tool command didn't pass the argument %q", argument)
				}
			}
		}
		for _, msg := range test.outputMsgs {
			Expect(string(output)).To(MatchRegexp(msg), "The output of the executed tool is not as expected")
		}
	}
},
	Entry("[test_id:42850] Oslat - Verify that the tool is working properly with valid environment variables values", getValidValuesTests(oslat), positiveTesting),
	Entry("[test_id:42853] Oslat - Verify that the latency tool test should print an expected error message when passing invalid environment variables values", getNegativeTests(oslat), negativeTesting),
	Entry("[test_id:42115] Cyclictest - Verify that the tool is working properly with valid environment variables values", getValidValuesTests(cyclictest), positiveTesting),
	Entry("[test_id:42852] Cyclictest - Verify that the latency tool test should print an expected error message when passing invalid environment variables values", getNegativeTests(cyclictest), negativeTesting),
	Entry("[test_id:42849] Hwlatdetect - Verify that the tool is working properly with valid environment variables values", getValidValuesTests(hwlatdetect), positiveTesting),
	Entry("[test_id:42856] Hwlatdetect - Verify that the latency tool test should print an expected error message when passing invalid environment variables values", getNegativeTests(hwlatdetect), negativeTesting),
)

func setEnvAndGetDescription(tst latencyTest) string {
	sb := bytes.NewBufferString("")
	testName := tst.toolToTest
	if tst.toolToTest == "" {
		testName = "latency tools"
	}
	fmt.Fprintf(sb, "Run %s test : \n", testName)
	nonDefaultValues := false
	if tst.testDelay != "" {
		setEnvWriteDescription(latencyTestDelay, tst.testDelay, sb, &nonDefaultValues)
	}
	if tst.testTimeoutBuffer != "" {
		setEnvWriteDescription(latencyTestTimeoutBuffer, tst.testTimeoutBuffer, sb, &nonDefaultValues)
	}
	if tst.testRuntime != "" {
		setEnvWriteDescription(latencyTestRuntime, tst.testRuntime, sb, &nonDefaultValues)
	}
	if tst.testMaxLatency != "" {
		setEnvWriteDescription(maximumLatency, tst.testMaxLatency, sb, &nonDefaultValues)
	}
	if tst.oslatMaxLatency != "" {
		setEnvWriteDescription(oslatMaxLatency, tst.oslatMaxLatency, sb, &nonDefaultValues)
	}
	if tst.cyclictestMaxLatency != "" {
		setEnvWriteDescription(cyclictestMaxLatency, tst.cyclictestMaxLatency, sb, &nonDefaultValues)
	}
	if tst.hwlatdetectMaxLatency != "" {
		setEnvWriteDescription(hwlatdetecMaxLatency, tst.hwlatdetectMaxLatency, sb, &nonDefaultValues)
	}
	if tst.testCpus != "" {
		setEnvWriteDescription(latencyTestCpus, tst.testCpus, sb, &nonDefaultValues)
	}
	if tst.targetAllCpus != "" {
		setEnvWriteDescription(hwlatdetectTargetAllCpus, tst.targetAllCpus, sb, &nonDefaultValues)
	}
	if !nonDefaultValues {
		fmt.Fprint(sb, "With default values of the environment variables")
	}

	return sb.String()
}

func setEnvWriteDescription(envVar string, val string, sb *bytes.Buffer, flag *bool) {
	os.Setenv(envVar, val)
	fmt.Fprintf(sb, "%s = %s \n", envVar, val)
	*flag = true
}

func clearEnv() {
	os.Unsetenv(latencyTestDelay)
	os.Unsetenv(latencyTestTimeoutBuffer)
	os.Unsetenv(latencyTestRuntime)
	os.Unsetenv(maximumLatency)
	os.Unsetenv(oslatMaxLatency)
	os.Unsetenv(cyclictestMaxLatency)
	os.Unsetenv(hwlatdetecMaxLatency)
	os.Unsetenv(latencyTestCpus)
	os.Unsetenv(hwlatdetectTargetAllCpus)
}

func getValidValuesTests(toolToTest string) []latencyTest {
	var testSet []latencyTest

	//testRuntime: for tests with success message (hence anticipated to run the tools),let runtime be 30 seconds for most of the tests for two reasons:
	//1. to let the tools have their time to measure latency properly 2. have time to check that the pod phase turned running and not completed immediately
	//testCpus: for tests that expect a success output message, note that an even CPU number is needed, otherwise the test would fail with SMTAlignmentError

	successRuntime := "30"
	// Using a timeout value such that ginkgo timeout > runtime + latency to ensure successful runs
	successGinkgoTimeout := "200s"
	testSet = append(testSet, latencyTest{testDelay: "140", testRuntime: successRuntime, testMaxLatency: untunedLatencyThreshold, testCpus: "4", outputMsgs: []string{success}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
	testSet = append(testSet, latencyTest{testDelay: "0", testRuntime: successRuntime, testMaxLatency: untunedLatencyThreshold, testCpus: "4", outputMsgs: []string{success}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
	// Covers the scenario of BZ 2055267 as well
	testSet = append(testSet, latencyTest{testDelay: "0", testRuntime: successRuntime, testMaxLatency: untunedLatencyThreshold, testCpus: "6", outputMsgs: []string{success}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})

	testSet = append(testSet, latencyTest{testDelay: "1", testRuntime: successRuntime, testMaxLatency: untunedLatencyThreshold, testCpus: "4", outputMsgs: []string{success}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
	testSet = append(testSet, latencyTest{testDelay: "60", testRuntime: successRuntime, testMaxLatency: untunedLatencyThreshold, testCpus: "4", outputMsgs: []string{success}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
	testSet = append(testSet, latencyTest{testTimeoutBuffer: "155", testRuntime: successRuntime, testMaxLatency: untunedLatencyThreshold, testCpus: "4", outputMsgs: []string{success}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})

	if toolToTest != hwlatdetect {
		testSet = append(testSet, latencyTest{testRuntime: "1", testCpus: "4", outputMsgs: []string{skip, skipMaxLatency}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
	}
	if toolToTest == oslat {
		testSet = append(testSet, latencyTest{testRuntime: successRuntime, testMaxLatency: "1", oslatMaxLatency: untunedLatencyThreshold, testCpus: "4", outputMsgs: []string{success}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
		testSet = append(testSet, latencyTest{testRuntime: successRuntime, oslatMaxLatency: untunedLatencyThreshold, testCpus: "4", outputMsgs: []string{success}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
	}
	if toolToTest == cyclictest {
		testSet = append(testSet, latencyTest{testRuntime: successRuntime, testMaxLatency: "1", cyclictestMaxLatency: untunedLatencyThreshold, testCpus: "4", outputMsgs: []string{success}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
		testSet = append(testSet, latencyTest{testRuntime: successRuntime, cyclictestMaxLatency: untunedLatencyThreshold, testCpus: "4", outputMsgs: []string{success}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
	}
	if toolToTest == hwlatdetect {
		testSet = append(testSet, latencyTest{testRuntime: successRuntime, testMaxLatency: "1", hwlatdetectMaxLatency: untunedLatencyThreshold, testCpus: "4", outputMsgs: []string{success}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
		testSet = append(testSet, latencyTest{testRuntime: successRuntime, hwlatdetectMaxLatency: untunedLatencyThreshold, testCpus: "4", outputMsgs: []string{success}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
		testSet = append(testSet, latencyTest{testRuntime: successRuntime, testMaxLatency: untunedLatencyThreshold, testCpus: "4", outputMsgs: []string{success}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
		// HWLATDETECT_TARGET_ALL_CPUS unset defaults to "false", so the test targets only the CPUs assigned to the pod.
		testSet = append(testSet, latencyTest{testRuntime: successRuntime, hwlatdetectMaxLatency: untunedLatencyThreshold, testCpus: "4", outputMsgs: []string{success, hwlatdetectPodCpusMsg}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
		// HWLATDETECT_TARGET_ALL_CPUS explicitly set to "false" behaves the same as unset (target only the pod CPUs).
		testSet = append(testSet, latencyTest{testRuntime: successRuntime, hwlatdetectMaxLatency: untunedLatencyThreshold, testCpus: "4", targetAllCpus: "false", outputMsgs: []string{success, hwlatdetectPodCpusMsg}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
		// HWLATDETECT_TARGET_ALL_CPUS set to "true" targets all the online CPUs on the node.
		testSet = append(testSet, latencyTest{testRuntime: successRuntime, hwlatdetectMaxLatency: untunedLatencyThreshold, testCpus: "4", targetAllCpus: "true", outputMsgs: []string{success, hwlatdetectAllCpusMsg}, toolToTest: toolToTest, ginkgoTimeout: successGinkgoTimeout})
	}
	return testSet
}

func getNegativeTests(toolToTest string) []latencyTest {
	var testSet []latencyTest
	latencyFailureMsg := latencyFail
	if toolToTest == hwlatdetect {
		latencyFailureMsg = hwlatdetectFail
	}

	// BZ 2094046: need SMT active on pool to add the HT-specific test. One node is enough (pool shares same config).
	var htEnabled bool
	if toolToTest == oslat || toolToTest == cyclictest {
		workerNodes, err := nodes.GetByLabels(testutils.NodeSelectorLabels)
		if err == nil && len(workerNodes) > 0 {
			htEnabled, _ = nodes.IsSMTActive(context.Background(), &workerNodes[0])
		}
	}

	testSet = append(testSet, latencyTest{testDelay: "0", testRuntime: "5", testMaxLatency: "1", testCpus: "4", outputMsgs: []string{latencyFailureMsg, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testRuntime: fmt.Sprint(math.MaxInt32 + 1), testCpus: "4", outputMsgs: []string{invalidNumberRuntime, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testRuntime: "-1", testMaxLatency: "1", testCpus: "4", outputMsgs: []string{invalidNumberRuntime, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testRuntime: "5", testMaxLatency: "-2", testCpus: "4", outputMsgs: []string{invalidNumberMaxLatency, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testRuntime: "1H", testCpus: "4", outputMsgs: []string{incorrectRuntime, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testRuntime: "2", testMaxLatency: "&", testCpus: "4", outputMsgs: []string{incorrectMaxLatency, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testRuntime: "2", testMaxLatency: fmt.Sprint(math.MaxInt32 + 1), testCpus: "4", outputMsgs: []string{invalidNumberMaxLatency, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testDelay: "J", testCpus: "4", outputMsgs: []string{incorrectDelay, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testDelay: fmt.Sprint(math.MaxInt32 + 1), testCpus: "4", outputMsgs: []string{invalidNumberDelay, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testDelay: "-5", testCpus: "4", outputMsgs: []string{invalidNumberDelay, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testRuntime: "2", testMaxLatency: "1", testCpus: "p", outputMsgs: []string{incorrectCpuNumber, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testRuntime: "2", testMaxLatency: "1", testCpus: fmt.Sprint(math.MaxInt32 + 1), outputMsgs: []string{invalidCpuNumber, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testRuntime: "2", testCpus: "-1", outputMsgs: []string{invalidCpuNumber, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testRuntime: "2", testCpus: "0", outputMsgs: []string{invalidCpuNumber, fail}, toolToTest: toolToTest})
	// LATENCY_TEST_CPUS must be set to an even number; omitting it must fail the test.
	testSet = append(testSet, latencyTest{testRuntime: "2", outputMsgs: []string{cpusRequiredEven, fail}, toolToTest: toolToTest})
	// LATENCY_TEST_CPUS must be set to an even number; an odd value must fail the test.
	testSet = append(testSet, latencyTest{testRuntime: "2", testMaxLatency: untunedLatencyThreshold, testCpus: "5", outputMsgs: []string{cpusRequiredEven, fail}, toolToTest: toolToTest})

	// LATENCY_TEST_TIMEOUT_BUFFER must be a valid integer, reject non-numeric, and negative values.
	testSet = append(testSet, latencyTest{testTimeoutBuffer: "J", testCpus: "4", outputMsgs: []string{incorrectTimeoutBuffer, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testTimeoutBuffer: fmt.Sprint(math.MaxInt32 + 1), testCpus: "4", outputMsgs: []string{invalidNumberTimeoutBuffer, fail}, toolToTest: toolToTest})
	testSet = append(testSet, latencyTest{testTimeoutBuffer: "-5", testCpus: "4", outputMsgs: []string{invalidNumberTimeoutBuffer, fail}, toolToTest: toolToTest})

	if toolToTest == oslat {
		testSet = append(testSet, latencyTest{testRuntime: "2", oslatMaxLatency: "&", testCpus: "4", outputMsgs: []string{incorrectOslatMaxLatency, fail}, toolToTest: toolToTest})
		testSet = append(testSet, latencyTest{testRuntime: "2", oslatMaxLatency: fmt.Sprint(math.MaxInt32 + 1), testCpus: "4", outputMsgs: []string{invalidNumberOslatMaxLatency, fail}, toolToTest: toolToTest})
		testSet = append(testSet, latencyTest{testRuntime: "2", oslatMaxLatency: "-3", testCpus: "4", outputMsgs: []string{invalidNumberOslatMaxLatency, fail}, toolToTest: toolToTest})
		if htEnabled {
			testSet = append(testSet, latencyTest{testRuntime: "2", testCpus: "2", oslatMaxLatency: untunedLatencyThreshold, outputMsgs: []string{unexpectedError, fail}, toolToTest: toolToTest})
		}
	}
	if toolToTest == cyclictest {
		testSet = append(testSet, latencyTest{testRuntime: "2", cyclictestMaxLatency: "&", testCpus: "4", outputMsgs: []string{incorrectCyclictestMaxLatency, fail}, toolToTest: toolToTest})
		testSet = append(testSet, latencyTest{testRuntime: "2", cyclictestMaxLatency: fmt.Sprint(math.MaxInt32 + 1), testCpus: "4", outputMsgs: []string{invalidNumberCyclictestMaxLatency, fail}, toolToTest: toolToTest})
		testSet = append(testSet, latencyTest{testRuntime: "2", cyclictestMaxLatency: "-3", testCpus: "4", outputMsgs: []string{invalidNumberCyclictestMaxLatency, fail}, toolToTest: toolToTest})
		if htEnabled {
			testSet = append(testSet, latencyTest{testRuntime: "2", testCpus: "2", cyclictestMaxLatency: untunedLatencyThreshold, outputMsgs: []string{unexpectedError, fail}, toolToTest: toolToTest})
		}
	}
	if toolToTest == hwlatdetect {
		testSet = append(testSet, latencyTest{testRuntime: "2", hwlatdetectMaxLatency: "&", testCpus: "4", outputMsgs: []string{incorrectHwlatdetectMaxLatency, fail}, toolToTest: toolToTest})
		testSet = append(testSet, latencyTest{testRuntime: "2", hwlatdetectMaxLatency: fmt.Sprint(math.MaxInt32 + 1), testCpus: "4", outputMsgs: []string{invalidNumberHwlatdetectMaxLatency, fail}, toolToTest: toolToTest})
		testSet = append(testSet, latencyTest{testRuntime: "2", hwlatdetectMaxLatency: "-3", testCpus: "4", outputMsgs: []string{invalidNumberHwlatdetectMaxLatency, fail}, toolToTest: toolToTest})
		// HWLATDETECT_TARGET_ALL_CPUS must be either "true" or "false", reject any other value.
		testSet = append(testSet, latencyTest{testRuntime: "2", hwlatdetectMaxLatency: untunedLatencyThreshold, testCpus: "4", targetAllCpus: misspelledBoolValue, outputMsgs: []string{incorrectTargetAllCpus, fail}, toolToTest: toolToTest})
	}
	return testSet
}
