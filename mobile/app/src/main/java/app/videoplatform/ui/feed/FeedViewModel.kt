package app.videoplatform.ui.feed

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import androidx.paging.Pager
import androidx.paging.PagingConfig
import androidx.paging.PagingData
import androidx.paging.cachedIn
import app.videoplatform.data.FeedPagingSource
import app.videoplatform.data.api.VideoPlatformApi
import app.videoplatform.data.api.VideoSummaryDto
import dagger.hilt.android.lifecycle.HiltViewModel
import javax.inject.Inject
import kotlinx.coroutines.flow.Flow

@HiltViewModel
class FeedViewModel @Inject constructor(
    private val api: VideoPlatformApi,
) : ViewModel() {

    val feed: Flow<PagingData<VideoSummaryDto>> = Pager(
        config = PagingConfig(
            pageSize = 20,
            // Prefetch a screen ahead so the next row is ready before the user
            // reaches it, without loading a whole extra page speculatively.
            prefetchDistance = 5,
            // Placeholders need a known total count; a cursor-paginated API
            // does not have one, and faking it produces wrong scrollbars.
            enablePlaceholders = false,
            initialLoadSize = 20,
        ),
        pagingSourceFactory = { FeedPagingSource(api, FeedPagingSource.Feed.HOME) },
    ).flow
        // cachedIn survives configuration changes, so a rotation does not
        // re-fetch every page the user has already scrolled through.
        .cachedIn(viewModelScope)
}
