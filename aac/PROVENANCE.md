# Where package aac comes from

The decoder was written clean-room: from the AAC specification and
general DSP knowledge, without opening, fetching or searching any other
AAC decoder's source. ffmpeg was used only as a black box, to compare
output. The standard's fixed data tables, of which there is exactly one
correct version, were taken as data only, never with the code around
them. This lists the source of each part.

## Syntax and decoding process

- **raw_data_block** (`decoder.go`): SCE, CPE, LFE, DSE, FIL and END;
  ics_info; section_data; scale_factor_data with its three running values
  (scalefactor, intensity position, noise energy with its 9-bit first
  value); pulse_data; tns_data; spectral_data with escapes. From the AAC
  LC syntax of ISO/IEC 14496-3. Prediction, gain control and coupling are
  not AAC LC and are refused.
- **Decoding process** (`decoder.go`): inverse quantization
  sign(q)|q|^(4/3) 2^((sf-100)/4); noise substitution (random values
  scaled to the band's energy); M/S and intensity stereo; TNS as the
  all-pole lattice that undoes an encoder's prediction-error filter; the
  filterbank's four window sequences and overlap-add. From the decoding
  process of ISO/IEC 14496-3.
- **LATM** (`latm.go`): AudioMuxElement with muxConfigPresent = 1,
  StreamMuxConfig (audioMuxVersion 0 and 1, LatmGetValue),
  AudioSpecificConfig and GASpecificConfig, PayloadLengthInfo, from the
  transport syntax of ISO/IEC 14496-3 (1.7.3); AAC over RTP as RFC 3016
  and the A2DP specification describe it.

## Tables

- **Scalefactor bands** (`layout.go`): the long and short band tables for
  44.1 and 48 kHz (one table serves both). Read as numeric constants from
  two independent open-source AAC implementations (FFmpeg's `aactab.c`
  and FAAD2's `specrec.c`, the data arrays only) and confirmed identical.
- **Huffman codebooks** (`huffman_books_test.go`): the codewords and
  lengths of spectral codebooks 1-11 and the scalefactor codebook, read
  as data from FFmpeg's `aactab.c` and extracted by a script, not
  retyped. The tests check each is a complete prefix-free code. Which
  value tuple each index stands for (mixed-radix digits, value+LAV when
  signed, first value most significant) was worked out independently and
  then confirmed against FFmpeg's decoder-side value tables for every
  index of every codebook shape. The codebooks' shapes (dimension, signed,
  LAV) were checked the same way.
- **Decode tables** (`huffman_tables.go`): a two-level lookup on 9 bits,
  then a small table per long prefix; this package's own design, generated
  from the codebooks (`TestGenerateTables`).
- **Fixed-point tables** (`fixed_tables.go`): generated from formulas
  (`fixed_tables_test.go`): |q|^(4/3), 2^(i/4), the TNS coefficients, the
  sine window, the Kaiser-Bessel-derived window (the textbook
  construction: a Kaiser window's running sum, normalised and square-
  rooted; alpha 4 long and 6 short), and the transform's twiddles.

## Values measured against ffmpeg

- **TNS coefficients**: positive indices step pi/2 over (2^(res-1) - 0.5),
  negative ones over (2^(res-1) + 0.5); equal steps lost 25 dB.
- **TNS_MAX_BANDS**: 42 long-block bands at 44.1 kHz, 40 at 48 kHz, 14
  short ones at both. At 44.1 kHz 41 and 43 are off; at 48 kHz 39 and 41
  are (testdata's enc48 frames have filters reaching past band 40, and
  only 40 matches ffmpeg).

## Transform and numbers

- **IMDCT** (`Decoder.imdct`): the textbook factorisation: the MDCT's
  kernel cos((pi/n)(i+n0)(k+1/2)), n0 = (n+1)/2, folds into a DCT-IV of
  length n, computed with an n/2-point complex FFT between a pre- and a
  post-twiddle; the IMDCT is its transpose. General MDCT theory (Princen
  and Bradley; Malvar), as in every MDCT codec.
- **Fixed point**: this package's own design: the spectrum as int32 in
  units of 1/8, the transform as block floating point (normalised per
  block, halved per FFT stage), Q15 factors multiplied as two 32-bit
  products, digits by reciprocal multiply, because a Cortex-M0+ has no
  64-bit multiply and no divide.

## Checks

The test vectors in `testdata` are synthetic signals (tones, an attack,
clicks, noise), encoded by ffmpeg's AAC encoder and by an AAC LC encoder
written the same clean-room way (not part of this module), with ffmpeg's
decoding of each beside them. The decoder is within 1-2 output steps of
ffmpeg's (77-84 dB).

## History

- 2026-08: the tables, for an encoder.
- 2026-11: the decoder, in floating and fixed point.
- 2026-12: the fixed-point decoder made fast enough for a Cortex-M0+;
  here, the LATM reader, 48 kHz, and the floating-point decoder left out.
