// SPDX-License-Identifier: BSD-3-Clause

// Package aac decodes AAC LC (MPEG-2 and MPEG-4 Low Complexity AAC), the
// other codec phones send over A2DP, at 44.1 or 48 kHz in one or two
// channels, in integers only: fast enough for real time on a Cortex-M0+
// without an FPU (Pico W), and allocation-free per frame.
//
// A sink that offers AAC (a2dp.Sink.OfferAAC) gets each frame as an LATM
// AudioMuxElement, which Decoder.DecodeLATM decodes:
//
//	dec := aac.NewDecoder()
//	pcm := make([]int16, 2*aac.FrameSamples)
//	m, _ := st.Read(time.Second) // st.Codec == avdtp.CodecAAC
//	dec.DecodeLATM(m.Frames, pcm) // 1024 stereo samples at dec.Config().SampleRate
//
// Decoder.Decode takes bare raw_data_blocks instead, as other transports
// carry them. Not here: an encoder, HE-AAC (SBR, PS), and the tools AAC LC
// doesn't have (prediction, gain control, coupling).
//
// Written from the AAC LC syntax and decoding process of ISO/IEC 14496-3
// and textbook DSP, without reading any other AAC decoder's source; the
// standard's fixed data (Huffman codebooks, scalefactor bands) was taken
// as data only, and the decoder checked against ffmpeg's as a black box.
// PROVENANCE.md says where each part comes from.
package aac
