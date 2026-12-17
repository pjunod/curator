package dovi

// The HEVC sequence parameter set carries the stream's own colour
// description in its VUI: colour_primaries, transfer_characteristics and
// matrix_coeffs (ITU-T H.265 §E.2.1). A container may repeat them (the
// Matroska Colour element, the MP4 'colr' box) but need not, and plenty of
// UHD Blu-ray remuxes written by mkvmerge carry no Colour element at all: the
// PQ transfer that makes them HDR10 is only in the bitstream. Reading the SPS
// is a measurement of the file (ADR 0013), not an inference from its name.
//
// It lives beside the RPU and SEI readers because it shares their bit reader
// and emulation-prevention handling; this package is where the probe reads
// HEVC bitstream structures.

const nalSPS = 33

// HVCCTransfer returns the VUI transfer_characteristics of the first SPS in
// an HEVCDecoderConfigurationRecord (ISO/IEC 14496-15 §8.3.3.1), the
// CodecPrivate of an HEVC Matroska track and the body of an MP4 'hvcC' box.
// ok is false when the record holds no SPS, the SPS does not parse, or it
// carries no colour description; it never guesses.
func HVCCTransfer(hvcc []byte) (transfer int, ok bool) {
	// 22 bytes of fixed header, then numOfArrays; each array is one byte of
	// completeness/NAL type, a u16 count, and that many u16-length NAL units.
	if len(hvcc) < 23 || hvcc[0] != 1 {
		return 0, false
	}
	pos := 23
	for a := 0; a < int(hvcc[22]); a++ {
		if pos+3 > len(hvcc) {
			return 0, false
		}
		nalType := int(hvcc[pos] & 0x3F)
		count := int(hvcc[pos+1])<<8 | int(hvcc[pos+2])
		pos += 3
		for i := 0; i < count; i++ {
			if pos+2 > len(hvcc) {
				return 0, false
			}
			n := int(hvcc[pos])<<8 | int(hvcc[pos+1])
			pos += 2
			if pos+n > len(hvcc) {
				return 0, false
			}
			if nalType == nalSPS {
				return SPSTransfer(hvcc[pos : pos+n])
			}
			pos += n
		}
	}
	return 0, false
}

// SPSTransfer returns the VUI transfer_characteristics of one SPS NAL unit,
// header included and emulation prevention still in place.
func SPSTransfer(nal []byte) (transfer int, ok bool) {
	if len(nal) < 3 || int(nal[0]>>1)&0x3F != nalSPS {
		return 0, false
	}
	r := newBitReader(unescape(nal[2:]))
	r.skip(4) // sps_video_parameter_set_id
	maxSubLayersMinus1 := int(r.bits(3))
	r.skip(1) // sps_temporal_id_nesting_flag
	skipProfileTierLevel(r, maxSubLayersMinus1)
	r.ue()           // sps_seq_parameter_set_id
	if r.ue() == 3 { // chroma_format_idc
		r.skip(1) // separate_colour_plane_flag
	}
	r.ue()        // pic_width_in_luma_samples
	r.ue()        // pic_height_in_luma_samples
	if r.flag() { // conformance_window_flag
		r.ue()
		r.ue()
		r.ue()
		r.ue()
	}
	r.ue() // bit_depth_luma_minus8
	r.ue() // bit_depth_chroma_minus8
	log2MaxPocLsb := int(r.ue()) + 4
	first := maxSubLayersMinus1
	if r.flag() { // sps_sub_layer_ordering_info_present_flag
		first = 0
	}
	for i := first; i <= maxSubLayersMinus1; i++ {
		r.ue() // sps_max_dec_pic_buffering_minus1
		r.ue() // sps_max_num_reorder_pics
		r.ue() // sps_max_latency_increase_plus1
	}
	for i := 0; i < 6; i++ {
		// log2_min_luma_coding_block_size_minus3 … max_transform_hierarchy_depth_intra
		r.ue()
	}
	if r.flag() { // scaling_list_enabled_flag
		if r.flag() { // sps_scaling_list_data_present_flag
			skipScalingListData(r)
		}
	}
	r.skip(2)     // amp_enabled_flag, sample_adaptive_offset_enabled_flag
	if r.flag() { // pcm_enabled_flag
		r.skip(8) // pcm sample bit depths
		r.ue()
		r.ue()
		r.skip(1) // pcm_loop_filter_disabled_flag
	}
	if !skipShortTermRefPicSets(r) {
		return 0, false
	}
	if r.flag() { // long_term_ref_pics_present_flag
		n := r.ue()
		if n > 32 {
			return 0, false
		}
		for i := uint64(0); i < n; i++ {
			r.skip(log2MaxPocLsb + 1) // lt_ref_pic_poc_lsb_sps, used_by_curr_pic_lt_sps_flag
		}
	}
	r.skip(2)      // sps_temporal_mvp_enabled_flag, strong_intra_smoothing_enabled_flag
	if !r.flag() { // vui_parameters_present_flag
		return 0, false
	}
	if r.flag() { // aspect_ratio_info_present_flag
		if r.bits(8) == 255 { // aspect_ratio_idc == EXTENDED_SAR
			r.skip(32)
		}
	}
	if r.flag() { // overscan_info_present_flag
		r.skip(1)
	}
	if !r.flag() { // video_signal_type_present_flag
		return 0, false
	}
	r.skip(4)      // video_format, video_full_range_flag
	if !r.flag() { // colour_description_present_flag
		return 0, false
	}
	r.skip(8) // colour_primaries
	transfer = int(r.bits(8))
	if !r.ok() {
		return 0, false
	}
	return transfer, true
}

// skipProfileTierLevel skips profile_tier_level(1, maxSubLayersMinus1).
func skipProfileTierLevel(r *bitReader, maxSubLayersMinus1 int) {
	r.skip(88) // general profile space … general_inbld/reserved flag
	r.skip(8)  // general_level_idc
	profilePresent := make([]bool, maxSubLayersMinus1)
	levelPresent := make([]bool, maxSubLayersMinus1)
	for i := 0; i < maxSubLayersMinus1; i++ {
		profilePresent[i] = r.flag()
		levelPresent[i] = r.flag()
	}
	if maxSubLayersMinus1 > 0 {
		r.skip(2 * (8 - maxSubLayersMinus1)) // reserved_zero_2bits
	}
	for i := 0; i < maxSubLayersMinus1; i++ {
		if profilePresent[i] {
			r.skip(88)
		}
		if levelPresent[i] {
			r.skip(8)
		}
	}
}

// skipScalingListData skips scaling_list_data() (H.265 §7.3.4).
func skipScalingListData(r *bitReader) {
	for sizeID := 0; sizeID < 4; sizeID++ {
		step := 1
		if sizeID == 3 {
			step = 3
		}
		for matrixID := 0; matrixID < 6; matrixID += step {
			if !r.flag() { // scaling_list_pred_mode_flag
				r.ue() // scaling_list_pred_matrix_id_delta
				continue
			}
			coefNum := min(64, 1<<(4+(sizeID<<1)))
			if sizeID > 1 {
				r.se() // scaling_list_dc_coef_minus8
			}
			for i := 0; i < coefNum; i++ {
				r.se() // scaling_list_delta_coef
			}
		}
	}
}

// skipShortTermRefPicSets skips num_short_term_ref_pic_sets and each
// st_ref_pic_set(i) (H.265 §7.3.7), whose inter-RPS form depends on how many
// delta POCs the set it predicts from had. false on a count no valid stream
// carries.
func skipShortTermRefPicSets(r *bitReader) bool {
	num := r.ue()
	if num > 64 {
		return false
	}
	numDeltaPocs := make([]int, num)
	for idx := 0; idx < int(num); idx++ {
		if idx > 0 && r.flag() { // inter_ref_pic_set_prediction_flag
			// delta_idx_minus1 is only present for the slice-header set
			// (idx == num), so the reference is always the previous set.
			r.skip(1) // delta_rps_sign
			r.ue()    // abs_delta_rps_minus1
			n := 0
			for j := 0; j <= numDeltaPocs[idx-1]; j++ {
				used := r.flag()
				useDelta := true
				if !used {
					useDelta = r.flag()
				}
				if used || useDelta {
					n++
				}
			}
			numDeltaPocs[idx] = n
			continue
		}
		neg, pos := r.ue(), r.ue()
		if neg > 16 || pos > 16 {
			return false
		}
		for i := uint64(0); i < neg+pos; i++ {
			r.ue()    // delta_poc_s{0,1}_minus1
			r.skip(1) // used_by_curr_pic_s{0,1}_flag
		}
		numDeltaPocs[idx] = int(neg + pos)
	}
	return r.ok()
}
